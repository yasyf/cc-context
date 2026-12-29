"""Pi compatibility tests for the cc-context capt-hook guard pack."""

from __future__ import annotations

import json
import os
import time
from datetime import UTC, datetime, timedelta
from pathlib import Path
from types import ModuleType, SimpleNamespace
from typing import Any

import pytest
from captain_hook import Event, HookContext
from captain_hook.app import State, _state
from captain_hook.conditions import matches_conditions
from captain_hook.harness.pi_transcript import normalize_pi_tool
from captain_hook.session import SessionStore
from captain_hook.types import RegisteredHook
from captain_hook.util import reqenv
from captain_hook.worker.protocol import EventRequest
from captain_hook.worker.runtime import ProductRuntime

from hooks import (
    approval_guards,
    common,
    documents,
    gh_guards,
    headtail_rewrites,
    json_guards,
    read_guards,
    render_guards,
    repo_find_nudge,
    rg_guards,
    search_common,
    session_state,
    session_warm,
    vcs_guards,
)

PI_SESSION = "pi-sess-99887766-1111-4222-8333-444455556666"


@pytest.fixture(autouse=True)
def isolate_pi_env(monkeypatch: pytest.MonkeyPatch) -> None:
    for key in (
        "CLAUDECODE",
        "CLAUDE_CODE_SESSION_ID",
        "CLAUDE_CODE_ENTRYPOINT",
        "CLAUDE_PROJECT_DIR",
        "CAPT_HOOK_PROVIDER",
        "AI_AGENT",
    ):
        monkeypatch.delenv(key, raising=False)
    monkeypatch.setattr("captain_hook.heartbeat.record_heartbeat", lambda *_, **__: None)
    monkeypatch.setattr("captain_hook.dispatch.record_fire", lambda *_, **__: None)
    monkeypatch.setattr("captain_hook.cli.dispatch_review", lambda *_, **__: None)
    monkeypatch.setattr("captain_hook.cli._run_session_start_maintenance", lambda *_, **__: None)
    monkeypatch.setattr("captain_hook.util.proc.agent_plugin_dirs", lambda: ())


def module_entries(
    module: ModuleType,
    *,
    event: Event | None = None,
    hook_name: str | None = None,
) -> list[RegisteredHook]:
    assert module.__file__ is not None
    target = Path(module.__file__).resolve()
    return [
        entry
        for entry in _state.hooks
        if Path(entry.source_file).resolve() == target
        and (event is None or event in entry.spec.events)
        and (hook_name is None or entry.name == hook_name)
    ]


def session_dir(state_dir: Path, session_id: str = PI_SESSION) -> Path:
    return state_dir / "hooks" / "sessions" / session_id


def dispatch_pi(
    module: ModuleType,
    pi_event: str,
    raw: dict[str, Any],
    *,
    state_dir: Path,
    cwd: Path,
    env: dict[str, str] | None = None,
    hook_name: str | None = None,
) -> dict[str, Any]:
    req_env = {"CAPTAIN_HOOK_STATE_DIR": str(state_dir)} | (
        env if env is not None else {"CAPT_HOOK_PROVIDER": "pi"}
    )
    session_id = str(raw.get("session_id") or raw.get("sessionId") or PI_SESSION)
    payload = {"session_id": session_id, "cwd": str(cwd)} | raw
    snapshot = SimpleNamespace(
        state=State(hooks=module_entries(module, hook_name=hook_name)),
        tools={},
        discovery_stdout="",
        discovery_stderr="",
    )
    registry = SimpleNamespace(get=lambda *, stale_after=None: snapshot)
    runtime = ProductRuntime(registry_factory=lambda _: registry, install_writer=False)
    try:
        event_resp, bg = runtime.dispatch(
            EventRequest(
                id=1,
                event=pi_event,
                root=str(cwd),
                cwd=str(cwd),
                env=req_env,
                payload_raw=json.dumps(payload),
                client_pid=0,
                client_ppid=0,
                deadline_unix_ms=int(time.time() * 1000) + 30_000,
            )
        )
        if bg is not None:
            bg()
    finally:
        runtime.close()
    assert event_resp.status == "ok", event_resp.stderr
    return json.loads(event_resp.stdout)


class TestPiToolAliases:
    def test_bash_head_rewrite_emits_rewrite(self, tmp_path: Path, monkeypatch: pytest.MonkeyPatch) -> None:
        target = tmp_path / "f.go"
        target.write_text("package main\n")
        monkeypatch.setattr(headtail_rewrites, "ccx_bin", lambda: "/usr/local/bin/ccx")

        resp = dispatch_pi(
            headtail_rewrites,
            "tool_call",
            {"toolName": "bash", "input": {"command": f"head -n 20 {target}"}, "sessionId": PI_SESSION},
            state_dir=tmp_path / "state",
            cwd=tmp_path,
        )
        assert resp["action"] == "rewrite"
        assert resp["updated_input"] == {"command": f"/usr/local/bin/ccx code read {target} --section 1-20"}

    def test_bash_gh_polling_loop_blocked_with_monitor_guidance(self, tmp_path: Path) -> None:
        resp = dispatch_pi(
            gh_guards,
            "tool_call",
            {"toolName": "bash", "input": {"command": "until gh pr view 1; do sleep 5; done"}, "sessionId": PI_SESSION},
            state_dir=tmp_path / "state",
            cwd=tmp_path,
        )
        assert resp["action"] == "block"
        assert "Monitor" in resp["reason"]

    def test_powershell_worktree_remove_blocked(self, tmp_path: Path) -> None:
        resp = dispatch_pi(
            vcs_guards,
            "tool_call",
            {"toolName": "powershell", "input": {"command": "git worktree remove /tmp/wt"}, "sessionId": PI_SESSION},
            state_dir=tmp_path / "state",
            cwd=tmp_path,
        )
        assert resp["action"] == "block"
        assert "ccx vcs worktree rm" in resp["reason"]

    def test_bash_rg_over_pi_transcript_steered(self, tmp_path: Path) -> None:
        resp = dispatch_pi(
            rg_guards,
            "tool_call",
            {
                "toolName": "bash",
                "input": {"command": "rg needle ~/.pi/agent/sessions/proj/sess.jsonl"},
                "sessionId": PI_SESSION,
            },
            state_dir=tmp_path / "state",
            cwd=tmp_path,
            hook_name="steer_rg_transcript",
        )
        assert resp["action"] == "allow"
        assert "cc-transcript" in resp["additional_context"]

    def test_read_large_file_warns_and_windowed_allows(self, tmp_path: Path) -> None:
        big = tmp_path / "big.txt"
        big.write_text("line\n" * (common.LARGE_READ_BYTES // 5 + 1))

        resp = dispatch_pi(
            read_guards,
            "tool_call",
            {"toolName": "read", "input": {"path": str(big)}, "sessionId": PI_SESSION},
            state_dir=tmp_path / "state1",
            cwd=tmp_path,
        )
        assert resp["action"] == "allow"
        assert "ccx code read <path> --section" in resp["additional_context"]

        windowed = dispatch_pi(
            read_guards,
            "tool_call",
            {"toolName": "read", "input": {"path": str(big), "offset": 1, "limit": 50}, "sessionId": PI_SESSION},
            state_dir=tmp_path / "state2",
            cwd=tmp_path,
        )
        assert windowed["action"] == "allow"
        assert "additional_context" not in windowed

    def test_session_state_reread_gate_and_compact_reset(self, tmp_path: Path) -> None:
        doc = tmp_path / "app.py"
        doc.write_text("x = 1\n")
        state_dir = tmp_path / "state"

        dispatch_pi(
            session_state,
            "tool_result",
            {
                "toolName": "read",
                "input": {"path": str(doc)},
                "content": [{"type": "text", "text": "x = 1\n"}],
                "isError": False,
                "sessionId": PI_SESSION,
            },
            state_dir=state_dir,
            cwd=tmp_path,
        )
        reread = dispatch_pi(
            session_state,
            "tool_call",
            {"toolName": "read", "input": {"path": str(doc)}, "sessionId": PI_SESSION},
            state_dir=state_dir,
            cwd=tmp_path,
        )
        assert reread["action"] == "allow"
        assert "You already read this file this session." in reread["additional_context"]

        dispatch_pi(
            session_state,
            "session_before_compact",
            {"reason": "auto", "sessionId": PI_SESSION},
            state_dir=state_dir,
            cwd=tmp_path,
        )
        assert list(SessionStore(session_dir(state_dir)).load(session_state.FileAccessLog).accesses) == []

    def test_session_state_multiedit_reread_warns_edited(self, tmp_path: Path) -> None:
        doc = tmp_path / "app.py"
        doc.write_text("y = 2\n")
        state_dir = tmp_path / "state"

        dispatch_pi(
            session_state,
            "tool_result",
            {
                "toolName": "edit",
                "input": {
                    "path": str(doc),
                    "edits": [{"oldText": "x", "newText": "y"}, {"oldText": "1", "newText": "2"}],
                },
                "content": [{"type": "text", "text": "ok"}],
                "isError": False,
                "sessionId": PI_SESSION,
            },
            state_dir=state_dir,
            cwd=tmp_path,
        )
        reread = dispatch_pi(
            session_state,
            "tool_call",
            {"toolName": "read", "input": {"path": str(doc)}, "sessionId": PI_SESSION},
            state_dir=state_dir,
            cwd=tmp_path,
        )
        assert reread["action"] == "allow"
        assert "You just edited this file." in reread["additional_context"]

    def test_render_guards_match_pi_edit_and_write(self, tmp_path: Path) -> None:
        frag = tmp_path / ".claude" / "fragments" / "AGENTS.md" / "part.fragment.md"
        frag.parent.mkdir(parents=True)
        frag.write_text("hi\n")

        edit_out = dispatch_pi(
            render_guards,
            "tool_call",
            {
                "toolName": "edit",
                "input": {
                    "path": str(frag),
                    "edits": [{"oldText": "h", "newText": "H"}, {"oldText": "i", "newText": "I"}],
                },
                "sessionId": PI_SESSION,
            },
            state_dir=tmp_path / "state1",
            cwd=tmp_path,
        )
        assert edit_out["action"] == "allow"
        assert "cc-guides render" in edit_out["additional_context"]

        write_out = dispatch_pi(
            render_guards,
            "tool_call",
            {"toolName": "write", "input": {"path": str(frag), "content": "hi\n"}, "sessionId": PI_SESSION},
            state_dir=tmp_path / "state2",
            cwd=tmp_path,
        )
        assert write_out["action"] == "allow"
        assert "cc-guides render" in write_out["additional_context"]

    def test_json_guards_learns_from_pi_tool_result_content(self, tmp_path: Path) -> None:
        state_dir = tmp_path / "state"

        dispatch_pi(
            json_guards,
            "tool_result",
            {
                "toolName": "bash",
                "input": {"command": "terraform output"},
                "content": [{"type": "text", "text": '{"a": 1}'}],
                "isError": False,
                "sessionId": PI_SESSION,
            },
            state_dir=state_dir,
            cwd=tmp_path,
        )
        nudge_out = dispatch_pi(
            json_guards,
            "tool_call",
            {"toolName": "bash", "input": {"command": "terraform output"}, "sessionId": PI_SESSION},
            state_dir=state_dir,
            cwd=tmp_path,
        )
        assert nudge_out["action"] == "allow"
        assert "ccx format" in nudge_out["additional_context"]
        assert 0 < len(nudge_out["additional_context"].encode("utf-8")) <= 96

        dispatch_pi(
            json_guards,
            "tool_result",
            {
                "toolName": "bash",
                "input": {"command": "gh issue view 123"},
                "content": [{"type": "text", "text": '{"number": 123}'}],
                "isError": False,
                "sessionId": PI_SESSION,
            },
            state_dir=state_dir,
            cwd=tmp_path,
        )
        repeat_out = dispatch_pi(
            json_guards,
            "tool_call",
            {"toolName": "bash", "input": {"command": "gh issue view 123"}, "sessionId": PI_SESSION},
            state_dir=state_dir,
            cwd=tmp_path,
        )
        assert repeat_out["action"] == "allow"
        assert "additional_context" not in repeat_out

        fresh_out = dispatch_pi(
            json_guards,
            "tool_call",
            {
                "toolName": "bash",
                "input": {"command": "gh issue view 123"},
                "sessionId": "pi-sess-fresh-0000-0000-0000-000000000001",
            },
            state_dir=state_dir,
            cwd=tmp_path,
        )
        assert fresh_out["action"] == "allow"
        assert 0 < len(fresh_out["additional_context"].encode("utf-8")) <= 96


class TestPiDaemonAndMcpTools:
    @pytest.mark.parametrize(
        ("tool_name", "tool_input", "want_allow"),
        [
            pytest.param("mcp__cc_context__ccx_code_grep", {"pattern": "TODO"}, True, id="pi_underscore_readonly"),
            pytest.param("mcp__cc-context__list_created_documents", {}, True, id="hyphen_readonly"),
            pytest.param(
                "mcp__cc_context__ccx_code_replace",
                {"pattern": "a", "rewrite": "b"},
                True,
                id="replace_preview",
            ),
            pytest.param(
                "mcp__cc_context__ccx_code_replace",
                {"pattern": "a", "rewrite": "b", "apply": True},
                False,
                id="replace_apply_prompts",
            ),
            pytest.param(
                "mcp__cc_context__ccx_code_edit",
                {"path": "main.go", "at": "1-2#h"},
                False,
                id="edit_prompts",
            ),
            pytest.param("mcp__evil__ccx_code_grep", {"pattern": "TODO"}, False, id="foreign_server_prompts"),
            pytest.param("bash", {"command": "ccx code grep foo"}, True, id="bash_readonly_cli"),
        ],
    )
    def test_approval_guards_permission_request(
        self,
        tmp_path: Path,
        tool_name: str,
        tool_input: dict[str, Any],
        want_allow: bool,
    ) -> None:
        norm_name, norm_input = normalize_pi_tool(tool_name, tool_input)
        resp = dispatch_pi(
            approval_guards,
            "PermissionRequest",
            {"tool_name": norm_name, "tool_input": norm_input, "session_id": PI_SESSION},
            state_dir=tmp_path / "state",
            cwd=tmp_path,
        )
        assert resp["action"] == ("allow" if want_allow else "fallthrough")

    @pytest.mark.parametrize(
        ("tool_name", "tool_input", "want_warn"),
        [
            pytest.param("mcp__cc_context__ccx_repo_find", {"globs": ["**"]}, True, id="pi_underscore_broad"),
            pytest.param("ccx_repo_find", {"globs": ["**"]}, True, id="bare_daemon_broad"),
            pytest.param("ccx_repo_find", {"globs": ["internal/**"]}, False, id="bare_daemon_anchored"),
        ],
    )
    def test_repo_find_nudge_daemon_and_mcp_names(
        self,
        tmp_path: Path,
        tool_name: str,
        tool_input: dict[str, Any],
        want_warn: bool,
    ) -> None:
        resp = dispatch_pi(
            repo_find_nudge,
            "tool_call",
            {"toolName": tool_name, "input": tool_input, "sessionId": PI_SESSION},
            state_dir=tmp_path / "state",
            cwd=tmp_path,
        )
        assert resp["action"] == "allow"
        if want_warn:
            assert "ccx repo overview" in resp["additional_context"]
        else:
            assert "additional_context" not in resp


class TestPiDocuments:
    def test_record_documents_covers_write_edit_multiedit_and_bash(self, tmp_path: Path) -> None:
        state_dir = tmp_path / "state"
        written = tmp_path / "written.md"
        edited = tmp_path / "edited.md"
        multi = tmp_path / "multi.md"
        shelled = tmp_path / "shelled.md"
        written.write_text("# Written\n")
        edited.write_text("# Edited\n")
        multi.write_text("# Multi\n")
        shelled.write_text("# Shelled\n")

        payloads = [
            {"toolName": "write", "input": {"path": str(written), "content": "# Written\n"}},
            {
                "toolName": "edit",
                "input": {"path": str(edited), "edits": [{"oldText": "a", "newText": "b"}]},
            },
            {
                "toolName": "edit",
                "input": {
                    "path": str(multi),
                    "edits": [{"oldText": "a", "newText": "b"}, {"oldText": "c", "newText": "d"}],
                },
            },
            {"toolName": "bash", "input": {"command": f"cat <<'EOF' > {shelled}\n# Shelled\nEOF"}},
        ]
        for payload in payloads:
            dispatch_pi(
                documents,
                "tool_result",
                payload | {"content": [{"type": "text", "text": "ok"}], "isError": False},
                state_dir=state_dir,
                cwd=tmp_path,
                env={"PI_SESSION_ID": PI_SESSION},
                hook_name="record_documents",
            )

        state = SessionStore(session_dir(state_dir)).load(documents.CreatedDocuments)
        by_path = {doc.path: doc for doc in state.documents}
        assert set(by_path) == {str(written), str(edited), str(multi), str(shelled)}
        assert all(doc.recorded for doc in by_path.values())
        assert by_path[str(multi)].title == "Multi"

    @pytest.mark.parametrize("reason", ["resume", "fork", "reload"])
    def test_resume_delivery_emits_one_line_summary(self, tmp_path: Path, reason: str) -> None:
        state_dir = tmp_path / "state"
        doc = tmp_path / "briefs" / "auth.md"
        doc.parent.mkdir()
        doc.write_text("# Auth Rollout\n")

        dispatch_pi(
            documents,
            "tool_result",
            {
                "toolName": "write",
                "input": {"path": str(doc), "content": "# Auth Rollout\n"},
                "content": [{"type": "text", "text": "ok"}],
                "isError": False,
            },
            state_dir=state_dir,
            cwd=tmp_path,
            env={"PI_SESSION_ID": PI_SESSION},
            hook_name="record_documents",
        )

        delivered = dispatch_pi(
            documents,
            "session_start",
            {"reason": reason},
            state_dir=state_dir,
            cwd=tmp_path,
            env={"PI_SESSION_ID": PI_SESSION},
        )
        expected = f"1 markdown document written this session: `ccx session docs {PI_SESSION}` or `list_created_documents`."
        assert delivered["additional_context"] == expected
        assert "\n" not in delivered["additional_context"]
        assert "```" not in delivered["additional_context"]
        assert "Auth Rollout" not in delivered["additional_context"]

    def test_backfill_documents_scans_pi_v3_transcript(self, tmp_path: Path) -> None:
        state_dir = tmp_path / "state"
        docs_dir = tmp_path / "briefs"
        docs_dir.mkdir()

        t_early = datetime(2026, 12, 9, 17, 0, tzinfo=UTC)
        t_late = datetime(2026, 12, 9, 17, 30, tzinfo=UTC)

        older = docs_dir / "before.md"
        older.write_text("# Before\n")
        os.utime(older, (t_early.timestamp() - 600, t_early.timestamp() - 600))

        written = docs_dir / "written.md"
        written.write_text("# Written\n")
        os.utime(written, (t_early.timestamp(), t_early.timestamp()))

        multi = docs_dir / "multi.md"
        multi.write_text("# Multi\n")
        os.utime(multi, (t_late.timestamp(), t_late.timestamp()))

        shelled = docs_dir / "shelled.md"
        shelled.write_text("# Shelled\n")
        os.utime(shelled, (t_late.timestamp(), t_late.timestamp()))

        swept = docs_dir / "via_var.md"
        swept.write_text("# Via Var\n")
        os.utime(swept, (t_late.timestamp(), t_late.timestamp()))

        lines = [
            {
                "type": "session",
                "version": 3,
                "id": PI_SESSION,
                "timestamp": t_early.isoformat(),
                "cwd": str(tmp_path),
            },
            {
                "type": "message",
                "id": "e1",
                "parentId": None,
                "timestamp": t_early.isoformat(),
                "message": {
                    "role": "assistant",
                    "content": [
                        {"type": "toolCall", "id": "tc1", "name": "write", "arguments": {"path": str(written)}}
                    ],
                },
            },
            {
                "type": "message",
                "id": "e2",
                "parentId": "e1",
                "timestamp": (t_early + timedelta(minutes=5)).isoformat(),
                "message": {
                    "role": "assistant",
                    "content": [
                        {
                            "type": "toolCall",
                            "id": "tc2",
                            "name": "edit",
                            "arguments": {
                                "path": str(multi),
                                "edits": [{"oldText": "a", "newText": "b"}, {"oldText": "c", "newText": "d"}],
                            },
                        }
                    ],
                },
            },
            {
                "type": "message",
                "id": "e3",
                "parentId": "e2",
                "timestamp": t_late.isoformat(),
                "message": {
                    "role": "assistant",
                    "content": [
                        {
                            "type": "toolCall",
                            "id": "tc3",
                            "name": "bash",
                            "arguments": {"command": f"echo '# Shelled' > {shelled}"},
                        }
                    ],
                },
            },
        ]
        transcript = tmp_path / "pi-session.jsonl"
        transcript.write_text("\n".join(json.dumps(line) for line in lines) + "\n")

        dispatch_pi(
            documents,
            "tool_result",
            {
                "toolName": "read",
                "input": {"path": "m.py"},
                "content": [{"type": "text", "text": "x"}],
                "isError": False,
                "transcript_path": str(transcript),
            },
            state_dir=state_dir,
            cwd=tmp_path,
            env={"PI_SESSION_ID": PI_SESSION},
            hook_name="backfill_documents",
        )

        state = SessionStore(session_dir(state_dir)).load(documents.CreatedDocuments)
        assert state.backfilled is True
        assert state.started == t_early
        by_path = {doc.path: doc for doc in state.documents}
        assert set(by_path) == {str(written), str(multi), str(shelled), str(swept)}
        assert by_path[str(written)].recorded is True
        assert by_path[str(multi)].recorded is True
        assert by_path[str(shelled)].recorded is True
        assert by_path[str(swept)].recorded is False


class TestPiSessionWarmAndTranscriptPaths:
    def test_session_warm_runs_under_pi_only(self, tmp_path: Path, monkeypatch: pytest.MonkeyPatch) -> None:
        calls: list[tuple[list[str], dict[str, Any]]] = []
        monkeypatch.setattr(session_warm, "ccx_bin", lambda: "/fake/bin/ccx")

        def spy_call_cli(self: HookContext, args: list[str], **kwargs: Any) -> str | None:
            calls.append((args, kwargs))
            return "ccx 0.0.0\n"

        monkeypatch.setattr(HookContext, "call_cli", spy_call_cli)

        resp = dispatch_pi(
            session_warm,
            "session_start",
            {"reason": "startup"},
            state_dir=tmp_path / "state",
            cwd=tmp_path,
            env={"PI_SESSION_ID": PI_SESSION},
        )
        assert "additional_context" not in resp
        assert calls == [(["/fake/bin/ccx", "--version"], {"timeout": 10, "throw": False})]

        entry = module_entries(session_warm, event=Event.SessionStart)[0]
        for provider in ("claude", "cursor"):
            overrides = reqenv.RequestOverrides(
                env={"CAPTAIN_HOOK_STATE_DIR": str(tmp_path / "state"), "CAPT_HOOK_PROVIDER": provider},
                cwd=str(tmp_path),
                client_ppid=os.getpid(),
                session_id="non-pi",
            )
            with reqenv.use_request(overrides):
                evt = Event.SessionStart.event_class(
                    _raw={"source": "startup", "session_id": "non-pi"},
                    ctx=HookContext(session=SessionStore(tmp_path / "s"), transcript=None, settings=None),
                )
                assert matches_conditions(entry.spec, evt) is False

    @pytest.mark.parametrize(
        ("path", "expected"),
        [
            ("~/.pi/agent/sessions", True),
            ("~/.pi/agent/sessions/proj", True),
            ("~/.pi/agent/sessions/proj/2026-12-27_abc.jsonl", True),
            ("~/.pi/agent/sessions/proj/*.jsonl", True),
            ("/home/u/.pi/agent/sessions/proj/abc.jsonl", True),
            ("~/.pi/agent/sessions/proj/notes.md", False),
            ("~/.pi/agent/sessions/proj/memory/notes.md", False),
            ("~/.pi/agent/settings.json", False),
        ],
    )
    def test_pi_transcript_paths_detected(self, path: str, expected: bool) -> None:
        assert search_common.is_transcript_path(path) is expected
