"""Cursor compatibility tests for the cc-context capt-hook guard pack and plugin packaging."""

from __future__ import annotations

import json
import stat
from pathlib import Path
from types import SimpleNamespace

import pytest
from captain_hook import Action, HookContext, PreToolUseEvent, Tool
from captain_hook.conditions import check_condition
from captain_hook.session import SessionStore

from hooks import approval_guards, cat_rewrites, common, headtail_rewrites, json_guards, render_guards, repo_find_nudge
from hooks import search_common, session_state


REPO_ROOT = Path(__file__).resolve().parents[3]


def pre_event(
    tool_name: str,
    tool_input: dict[str, object],
    *,
    cwd: Path | None = None,
) -> PreToolUseEvent:
    ctx = HookContext(
        session=SessionStore(None),
        transcript=None,
        settings=None,
    )
    raw: dict[str, object] = {"tool_name": tool_name, "tool_input": tool_input}
    if cwd is not None:
        raw["cwd"] = str(cwd)
    return PreToolUseEvent(_raw=raw, ctx=ctx)


def test_ccx_bin_resolves_from_cursor_plugin_root(tmp_path: Path, monkeypatch: pytest.MonkeyPatch) -> None:
    bin_dir = tmp_path / "plugin" / "bin"
    bin_dir.mkdir(parents=True)
    fake = bin_dir / "ccx"
    fake.write_text("#!/bin/sh\nexit 0\n")
    fake.chmod(fake.stat().st_mode | stat.S_IXUSR)

    monkeypatch.delenv("CLAUDE_PLUGIN_ROOT", raising=False)
    monkeypatch.setenv("CURSOR_PLUGIN_ROOT", str(tmp_path))
    assert common.ccx_bin() == str(fake)


def test_command_cwd_honors_cursor_shell_working_directory(tmp_path: Path) -> None:
    sub = tmp_path / "pkg"
    sub.mkdir()
    abs_evt = pre_event("Bash", {"command": "head -5 a.go", "working_directory": str(sub)}, cwd=tmp_path)
    assert common.command_cwd(abs_evt) == sub

    rel_evt = pre_event("Bash", {"command": "head -5 a.go", "working_directory": "pkg"}, cwd=tmp_path)
    assert common.command_cwd(rel_evt) == sub

    plain_evt = pre_event("Bash", {"command": "head -5 a.go"}, cwd=tmp_path)
    assert common.command_cwd(plain_evt) == tmp_path


def test_headtail_and_cat_use_working_directory_and_preserve_updated_input(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    sub = tmp_path / "sub"
    sub.mkdir()
    small = sub / "f.go"
    small.write_text("package sub\n")
    big = sub / "big.txt"
    big.write_text("x" * (common.LARGE_READ_BYTES + 128))
    monkeypatch.setattr(headtail_rewrites, "ccx_bin", lambda: "/usr/local/bin/ccx")
    monkeypatch.setattr(cat_rewrites, "ccx_bin", lambda: "/usr/local/bin/ccx")

    head_evt = pre_event(
        "Bash",
        {"command": "head -n 20 f.go", "working_directory": str(sub), "description": "peek f.go"},
        cwd=tmp_path,
    )
    rewritten_head = headtail_rewrites.headtail_to(head_evt, head_evt.cmd.line.occurrences[0])
    assert rewritten_head == "/usr/local/bin/ccx code read f.go --section 1-20"
    res = head_evt.rewrite_command(rewritten_head)
    assert res.action is Action.rewrite
    assert res.updated_input == {
        "command": "/usr/local/bin/ccx code read f.go --section 1-20",
        "working_directory": str(sub),
        "description": "peek f.go",
    }

    cat_evt = pre_event(
        "Bash",
        {"command": "cat big.txt", "working_directory": str(sub)},
        cwd=tmp_path,
    )
    rewritten_cat = cat_rewrites.cat_to(cat_evt, cat_evt.cmd.line.occurrences[0])
    assert rewritten_cat == "/usr/local/bin/ccx code read big.txt --full"
    cat_res = cat_evt.rewrite_command(rewritten_cat)
    assert cat_res.updated_input == {
        "command": "/usr/local/bin/ccx code read big.txt --full",
        "working_directory": str(sub),
    }


def test_shell_tool_name_matches_shell_tools_condition() -> None:
    cond = Tool(*common.SHELL_TOOLS)
    assert check_condition(cond, pre_event("Shell", {"command": "ls"})) is True
    assert check_condition(cond, pre_event("Bash", {"command": "ls"})) is True
    assert check_condition(cond, pre_event("Read", {"file_path": "a.go"})) is False


def test_cursor_mcp_tool_names() -> None:
    assert approval_guards.McpTool().check(SimpleNamespace(tool_name="MCP:Bash")) is True
    assert approval_guards.McpTool().check(SimpleNamespace(tool_name="MCP:Shell")) is True
    assert approval_guards.McpTool().check(SimpleNamespace(tool_name="Shell")) is False
    assert repo_find_nudge.mcp_repo_find("MCP:ccx_repo_find") is True
    assert repo_find_nudge.mcp_repo_find("MCP:ccx_code_grep") is False


def test_str_replace_path_supported_in_render_and_session_state(tmp_path: Path) -> None:
    frag = tmp_path / ".claude" / "fragments" / "AGENTS.md" / "part.fragment.md"
    frag.parent.mkdir(parents=True)
    frag.write_text("hi\n")

    evt = pre_event("StrReplace", {"path": str(frag), "old_string": "hi", "new_string": "bye"})
    assert check_condition(Tool(*common.EDIT_TOOLS), evt) is True
    assert render_guards.RenderSource().check(evt) is True
    assert session_state.resolved_path(evt) == frag.resolve()


def test_bash_stdout_accepts_cursor_post_tool_string() -> None:
    assert json_guards.bash_stdout('{"ok": true}') == '{"ok": true}'
    assert json_guards.bash_stdout({"stdout": '{"ok": true}'}) == '{"ok": true}'


@pytest.mark.parametrize(
    ("path", "expected"),
    [
        ("~/.cursor/projects/workspace/agent-transcripts/abc.jsonl", True),
        ("/home/u/.cursor/projects/workspace/agent-transcripts/", True),
        ("~/.cursor/projects/workspace/notes.md", False),
    ],
)
def test_cursor_transcript_paths_detected(path: str, expected: bool) -> None:
    assert search_common.is_transcript_path(path) is expected


def test_cursor_plugin_packaging_consistent_and_non_duplicating() -> None:
    claude_manifest = json.loads((REPO_ROOT / "plugin" / ".claude-plugin" / "plugin.json").read_text())
    cursor_manifest = json.loads((REPO_ROOT / ".cursor-plugin" / "plugin.json").read_text())
    assert cursor_manifest["version"] == claude_manifest["version"]
    assert cursor_manifest["name"] == claude_manifest["name"]

    mcp_path = REPO_ROOT / cursor_manifest["mcpServers"]
    hooks_path = REPO_ROOT / cursor_manifest["hooks"]
    skills_dir = REPO_ROOT / cursor_manifest["skills"]
    agents_dir = REPO_ROOT / cursor_manifest["agents"]

    assert mcp_path.is_file()
    assert hooks_path.is_file()
    skill_md = skills_dir / "ccx" / "SKILL.md"
    assert skill_md.is_file()
    skill_refs = sorted(p.name for p in (skills_dir / "ccx" / "reference").glob("*.md"))
    assert skill_refs == ["exec.md", "globs.md", "vcs.md", "web.md"]
    skill_text = skill_md.read_text()
    for ref in skill_refs:
        assert f"reference/{ref}" in skill_text, f"SKILL.md missing link to reference/{ref}"

    mcp_cfg = json.loads(mcp_path.read_text())
    assert mcp_cfg["mcpServers"]["cc-context"]["command"] == "${CURSOR_PLUGIN_ROOT}/plugin/scripts/mcp.sh"

    hooks_cfg = json.loads(hooks_path.read_text())
    assert hooks_cfg["version"] == 1
    assert hooks_cfg["hooks"]["sessionStart"]

    agents = sorted(p.name for p in agents_dir.glob("*.md"))
    assert agents == [
        "ci-triage.md",
        "dep-reader.md",
        "enumerator.md",
        "pr-review-triage.md",
        "web-fetch.md",
        "web-researcher.md",
    ]
    for name in agents:
        text = (agents_dir / name).read_text()
        assert "\nreadonly: true\n" in text, f"{name} missing readonly: true in frontmatter"
