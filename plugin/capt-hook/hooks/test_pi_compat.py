"""Pi compatibility tests for the cc-context capt-hook guard pack."""

from __future__ import annotations

import json
import os
from datetime import UTC, datetime, timedelta
from pathlib import Path
from types import ModuleType
from typing import Any

import pytest
from captain_hook import Action, BaseHookEvent, Event, HookContext, HookResult
from captain_hook.app import _state
from captain_hook.conditions import matches_conditions
from captain_hook.dispatch import execute_hook
from captain_hook.harness.pi import PiAdapter
from captain_hook.harness.registry import V1FrontendCall, use_dispatch
from captain_hook.protocol.v1 import format_v1_response, resolve_v1_event, v1_request_to_dsl_raw
from captain_hook.session import SessionStore
from captain_hook.testing.helpers import StubbedContext, stubbed_commands, validate_pi_envelope
from captain_hook.types import RegisteredHook
from captain_hook.util import reqenv
from spawnllm import BinaryAnswer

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
    web_guards,
)

PI_SESSION = "pi-sess-99887766-1111-4222-8333-444455556666"


@pytest.fixture(autouse=True)
def clear_claude_env(monkeypatch: pytest.MonkeyPatch) -> None:
    monkeypatch.delenv("CLAUDE_CODE_SESSION_ID", raising=False)
    monkeypatch.delenv("CLAUDE_CODE_ENTRYPOINT", raising=False)
    monkeypatch.delenv("CLAUDE_PROJECT_DIR", raising=False)


def module_entries(module: ModuleType, event: Event, *, hook_name: str | None = None) -> list[RegisteredHook]:
    assert module.__file__ is not None
    target = Path(module.__file__).resolve()
    return [
        entry
        for entry in _state.hooks
        if Path(entry.source_file).resolve() == target
        and event in entry.spec.events
        and (hook_name is None or entry.name == hook_name)
    ]


def dispatch_pi(
    module: ModuleType,
    pi_event: str,
    raw: dict[str, Any],
    *,
    session_dir: Path,
    state_dir: Path,
    cwd: Path,
    env: dict[str, str] | None = None,
    decide: dict[str, Any] | None = None,
    hook_name: str | None = None,
) -> tuple[V1FrontendCall, BaseHookEvent, list[tuple[RegisteredHook, HookResult | None, dict[str, Any] | None]]]:
    adapter = PiAdapter()
    req_env = {"CAPTAIN_HOOK_STATE_DIR": str(state_dir)} | (
        env if env is not None else {"CAPT_HOOK_PROVIDER": "pi"}
    )
    overrides = reqenv.RequestOverrides(
        env=req_env,
        cwd=str(cwd),
        client_ppid=os.getpid(),
        session_id=str(raw.get("sessionId") or req_env.get("PI_SESSION_ID") or PI_SESSION),
    )
    with reqenv.use_request(overrides):
        v1_call = adapter.to_v1_request(pi_event, raw, cwd=str(cwd))
        v1_event = resolve_v1_event(v1_call.request)
        canonical_raw = v1_request_to_dsl_raw(v1_call)
        normalized = v1_call.as_normalized(canonical_raw)
        base_ctx = HookContext(
            session=SessionStore(session_dir),
            transcript=None,
            settings=None,
            project_root=cwd,
        )
        ctx = StubbedContext.wrapping(base_ctx, decisions=decide) if decide is not None else base_ctx
        evt = v1_event.event_class(_raw=canonical_raw, ctx=ctx)
        entries = module_entries(module, v1_event, hook_name=hook_name)
        outcomes: list[tuple[RegisteredHook, HookResult | None, dict[str, Any] | None]] = []
        with use_dispatch(normalized):
            for entry in entries:
                result = (
                    execute_hook(entry, evt, session_dir=session_dir)
                    if matches_conditions(entry.spec, evt)
                    else None
                )
                envelope: dict[str, Any] | None = None
                if result is not None:
                    v1_resp = format_v1_response(
                        v1_call.request["type"],
                        v1_call.request["id"],
                        result,
                        ask_capable=v1_call.ask_capable,
                        session_env=v1_call.session_env,
                    )
                    envelope = adapter.from_v1_response(v1_resp, v1_call)
                    validate_pi_envelope(v1_event, result, envelope, entry.name)
                outcomes.append((entry, result, envelope))
        return v1_call, evt, outcomes


def fired(
    outcomes: list[tuple[RegisteredHook, HookResult | None, dict[str, Any] | None]],
) -> list[tuple[RegisteredHook, HookResult, dict[str, Any] | None]]:
    return [(entry, res, env) for entry, res, env in outcomes if res is not None]


class TestPiToolAliases:
    def test_bash_head_rewrite_emits_pi_envelope(self, tmp_path: Path, monkeypatch: pytest.MonkeyPatch) -> None:
        target = tmp_path / "f.go"
        target.write_text("package main\n")
        monkeypatch.setattr(headtail_rewrites, "ccx_bin", lambda: "/usr/local/bin/ccx")

        _, _, outcomes = dispatch_pi(
            headtail_rewrites,
            "tool_call",
            {"toolName": "bash", "input": {"command": f"head -n 20 {target}"}, "sessionId": PI_SESSION},
            session_dir=tmp_path / "s",
            state_dir=tmp_path / "state",
            cwd=tmp_path,
        )
        hits = fired(outcomes)
        assert len(hits) == 1
        _, res, env = hits[0]
        assert res.action is Action.rewrite
        assert env is not None
        assert env["updatedInput"] == {"command": f"/usr/local/bin/ccx code read {target} --section 1-20"}

    def test_bash_gh_polling_loop_blocked_with_monitor_guidance(self, tmp_path: Path) -> None:
        _, _, outcomes = dispatch_pi(
            gh_guards,
            "tool_call",
            {"toolName": "bash", "input": {"command": "until gh pr view 1; do sleep 5; done"}, "sessionId": PI_SESSION},
            session_dir=tmp_path / "s",
            state_dir=tmp_path / "state",
            cwd=tmp_path,
        )
        hits = fired(outcomes)
        assert len(hits) == 1
        _, res, env = hits[0]
        assert res.action is Action.block
        assert env is not None
        assert env["block"] is True
        assert "Monitor" in env["reason"]

    def test_powershell_worktree_remove_blocked(self, tmp_path: Path) -> None:
        _, _, outcomes = dispatch_pi(
            vcs_guards,
            "tool_call",
            {"toolName": "powershell", "input": {"command": "git worktree remove /tmp/wt"}, "sessionId": PI_SESSION},
            session_dir=tmp_path / "s",
            state_dir=tmp_path / "state",
            cwd=tmp_path,
        )
        hits = fired(outcomes)
        assert len(hits) == 1
        _, res, env = hits[0]
        assert res.action is Action.block
        assert env is not None
        assert env["block"] is True
        assert "ccx vcs worktree rm" in env["reason"]

    def test_bash_rg_over_pi_transcript_steered(self, tmp_path: Path) -> None:
        _, _, outcomes = dispatch_pi(
            rg_guards,
            "tool_call",
            {
                "toolName": "bash",
                "input": {"command": "rg needle ~/.pi/agent/sessions/proj/sess.jsonl"},
                "sessionId": PI_SESSION,
            },
            session_dir=tmp_path / "s",
            state_dir=tmp_path / "state",
            cwd=tmp_path,
            hook_name="steer_rg_transcript",
        )
        hits = fired(outcomes)
        assert len(hits) == 1
        _, res, env = hits[0]
        assert res.action is Action.warn
        assert env is not None
        assert "cc-transcript" in env["additionalContext"]

    def test_read_large_file_warns_and_windowed_allows(self, tmp_path: Path) -> None:
        big = tmp_path / "big.txt"
        big.write_text("line\n" * (common.LARGE_READ_BYTES // 5 + 1))

        _, _, outcomes = dispatch_pi(
            read_guards,
            "tool_call",
            {"toolName": "read", "input": {"path": str(big)}, "sessionId": PI_SESSION},
            session_dir=tmp_path / "s1",
            state_dir=tmp_path / "state",
            cwd=tmp_path,
        )
        hits = fired(outcomes)
        assert len(hits) == 1
        _, res, env = hits[0]
        assert res.action is Action.warn
        assert env is not None
        assert "ccx code read <path> --section" in env["additionalContext"]

        _, _, windowed = dispatch_pi(
            read_guards,
            "tool_call",
            {"toolName": "read", "input": {"path": str(big), "offset": 1, "limit": 50}, "sessionId": PI_SESSION},
            session_dir=tmp_path / "s2",
            state_dir=tmp_path / "state",
            cwd=tmp_path,
        )
        assert fired(windowed) == []

    def test_session_state_reread_gate_and_compact_reset(self, tmp_path: Path) -> None:
        doc = tmp_path / "app.py"
        doc.write_text("x = 1\n")
        sd = tmp_path / "s"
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
            session_dir=sd,
            state_dir=state_dir,
            cwd=tmp_path,
        )
        _, _, reread = dispatch_pi(
            session_state,
            "tool_call",
            {"toolName": "read", "input": {"path": str(doc)}, "sessionId": PI_SESSION},
            session_dir=sd,
            state_dir=state_dir,
            cwd=tmp_path,
        )
        hits = fired(reread)
        assert len(hits) == 1
        assert hits[0][2] is not None
        assert "You already read this file this session." in hits[0][2]["additionalContext"]

        dispatch_pi(
            session_state,
            "session_before_compact",
            {"reason": "auto", "sessionId": PI_SESSION},
            session_dir=sd,
            state_dir=state_dir,
            cwd=tmp_path,
        )
        assert list(SessionStore(sd).load(session_state.FileAccessLog).accesses) == []

    def test_session_state_multiedit_reread_warns_edited(self, tmp_path: Path) -> None:
        doc = tmp_path / "app.py"
        doc.write_text("y = 2\n")
        sd = tmp_path / "s"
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
            session_dir=sd,
            state_dir=state_dir,
            cwd=tmp_path,
        )
        _, _, reread = dispatch_pi(
            session_state,
            "tool_call",
            {"toolName": "read", "input": {"path": str(doc)}, "sessionId": PI_SESSION},
            session_dir=sd,
            state_dir=state_dir,
            cwd=tmp_path,
        )
        hits = fired(reread)
        assert len(hits) == 1
        assert hits[0][2] is not None
        assert "You just edited this file." in hits[0][2]["additionalContext"]

    def test_render_guards_match_pi_edit_and_write(self, tmp_path: Path) -> None:
        frag = tmp_path / ".claude" / "fragments" / "AGENTS.md" / "part.fragment.md"
        frag.parent.mkdir(parents=True)
        frag.write_text("hi\n")

        _, _, edit_out = dispatch_pi(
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
            session_dir=tmp_path / "s1",
            state_dir=tmp_path / "state",
            cwd=tmp_path,
        )
        edit_hits = fired(edit_out)
        assert len(edit_hits) == 1
        assert edit_hits[0][2] is not None
        assert "cc-guides render" in edit_hits[0][2]["additionalContext"]

        _, _, write_out = dispatch_pi(
            render_guards,
            "tool_call",
            {"toolName": "write", "input": {"path": str(frag), "content": "hi\n"}, "sessionId": PI_SESSION},
            session_dir=tmp_path / "s2",
            state_dir=tmp_path / "state",
            cwd=tmp_path,
        )
        write_hits = fired(write_out)
        assert len(write_hits) == 1
        assert write_hits[0][2] is not None
        assert "cc-guides render" in write_hits[0][2]["additionalContext"]

    def test_json_guards_learns_from_pi_tool_result_content(self, tmp_path: Path) -> None:
        sd = tmp_path / "s"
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
            session_dir=sd,
            state_dir=state_dir,
            cwd=tmp_path,
        )
        _, _, nudge_out = dispatch_pi(
            json_guards,
            "tool_call",
            {"toolName": "bash", "input": {"command": "terraform output"}, "sessionId": PI_SESSION},
            session_dir=sd,
            state_dir=state_dir,
            cwd=tmp_path,
        )
        hits = fired(nudge_out)
        assert len(hits) == 1
        assert hits[0][1].action is Action.warn
        assert hits[0][2] is not None
        assert "ccx format" in hits[0][2]["additionalContext"]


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
        _, _, outcomes = dispatch_pi(
            approval_guards,
            "PermissionRequest",
            {"toolName": tool_name, "input": tool_input, "sessionId": PI_SESSION},
            session_dir=tmp_path / "s",
            state_dir=tmp_path / "state",
            cwd=tmp_path,
        )
        hits = fired(outcomes)
        if want_allow:
            assert len(hits) == 1
            assert hits[0][1].action is Action.allow
            assert hits[0][2] == {"allow": True}
        else:
            assert hits == []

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
        _, _, outcomes = dispatch_pi(
            repo_find_nudge,
            "tool_call",
            {"toolName": tool_name, "input": tool_input, "sessionId": PI_SESSION},
            session_dir=tmp_path / "s",
            state_dir=tmp_path / "state",
            cwd=tmp_path,
        )
        hits = fired(outcomes)
        if want_warn:
            assert len(hits) == 1
            assert hits[0][1].action is Action.warn
            assert hits[0][2] is not None
            assert "ccx repo overview" in hits[0][2]["additionalContext"]
        else:
            assert hits == []


class TestPiSessionIdAndDocuments:
    def test_session_id_resolves_from_pi_session_id_env(self, tmp_path: Path) -> None:
        v1_call, evt, _ = dispatch_pi(
            documents,
            "session_start",
            {"reason": "startup"},
            session_dir=tmp_path / "s",
            state_dir=tmp_path / "state",
            cwd=tmp_path,
            env={"PI_SESSION_ID": PI_SESSION},
        )
        assert v1_call.request["context"]["session_id"] == PI_SESSION
        assert evt.session_id == PI_SESSION

    def test_record_documents_covers_write_edit_multiedit_and_bash(self, tmp_path: Path) -> None:
        sd = tmp_path / "s"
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
                session_dir=sd,
                state_dir=state_dir,
                cwd=tmp_path,
                env={"PI_SESSION_ID": PI_SESSION},
                hook_name="record_documents",
            )

        state = SessionStore(sd).load(documents.CreatedDocuments)
        by_path = {doc.path: doc for doc in state.documents}
        assert set(by_path) == {str(written), str(edited), str(multi), str(shelled)}
        assert all(doc.recorded for doc in by_path.values())
        assert by_path[str(multi)].title == "Multi"

    @pytest.mark.parametrize("reason", ["resume", "fork", "reload"])
    def test_compaction_and_resume_delivery_flow(self, tmp_path: Path, reason: str) -> None:
        sd = tmp_path / "s"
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
            session_dir=sd,
            state_dir=state_dir,
            cwd=tmp_path,
            env={"PI_SESSION_ID": PI_SESSION},
            hook_name="record_documents",
        )

        cmds = {
            f"cc-notes ledger list --label session:{PI_SESSION} --json": json.dumps([{"id": "led-pi"}]),
            "cc-notes ledger show led-pi --json": json.dumps(
                {"rows": [{"key": "auth", "fields": {"status": "open"}}]}
            ),
        }
        with stubbed_commands(cmds):
            dispatch_pi(
                documents,
                "session_before_compact",
                {"reason": "auto"},
                session_dir=sd,
                state_dir=state_dir,
                cwd=tmp_path,
                env={"PI_SESSION_ID": PI_SESSION},
                decide={"d0": BinaryAnswer(p_yes=0.92, confidence=0.95)},
            )

        pick = SessionStore(sd).load(documents.DocumentPick)
        assert pick.done is True
        assert pick.outcome == "picked"
        assert pick.picks == [str(doc)]

        _, _, delivered = dispatch_pi(
            documents,
            "session_start",
            {"reason": reason},
            session_dir=sd,
            state_dir=state_dir,
            cwd=tmp_path,
            env={"PI_SESSION_ID": PI_SESSION},
        )
        hits = fired(delivered)
        assert len(hits) == 1
        assert hits[0][1].action is Action.warn
        assert hits[0][2] is not None
        assert PI_SESSION in hits[0][2]["additionalContext"]
        assert "Auth Rollout" in hits[0][2]["additionalContext"]

        _, _, second = dispatch_pi(
            documents,
            "session_start",
            {"reason": reason},
            session_dir=sd,
            state_dir=state_dir,
            cwd=tmp_path,
            env={"PI_SESSION_ID": PI_SESSION},
        )
        assert fired(second) == []

    def test_deferred_delivery_via_pi_input_and_tool_result(self, tmp_path: Path) -> None:
        doc = tmp_path / "briefs" / "plan.md"
        doc.parent.mkdir()
        doc.write_text("# Plan\n")
        now = datetime(2026, 12, 9, 18, 0, tzinfo=UTC)

        sd1 = tmp_path / "s1"
        store1 = SessionStore(sd1)
        store1[documents.CreatedDocuments].set(
            documents.CreatedDocuments(
                documents=[documents.CreatedDocument(path=str(doc), modified=now, title="Plan", recorded=True)]
            )
        )
        store1[documents.DocumentPick].set(
            documents.DocumentPick(generation=1, done=True, delivered=False, total=1, picks=[str(doc)], outcome="picked")
        )
        _, _, prompt_out = dispatch_pi(
            documents,
            "input",
            {"text": "continue", "source": "interactive"},
            session_dir=sd1,
            state_dir=tmp_path / "state1",
            cwd=tmp_path,
            env={"PI_SESSION_ID": PI_SESSION},
        )
        prompt_hits = fired(prompt_out)
        assert len(prompt_hits) == 1
        assert prompt_hits[0][2] is not None
        assert "Plan" in prompt_hits[0][2]["additionalContext"]
        assert PI_SESSION in prompt_hits[0][2]["additionalContext"]

        sd2 = tmp_path / "s2"
        store2 = SessionStore(sd2)
        store2[documents.CreatedDocuments].set(
            documents.CreatedDocuments(
                documents=[documents.CreatedDocument(path=str(doc), modified=now, title="Plan", recorded=True)]
            )
        )
        store2[documents.DocumentPick].set(
            documents.DocumentPick(generation=1, done=True, delivered=False, total=1, picks=[str(doc)], outcome="picked")
        )
        _, _, tool_out = dispatch_pi(
            documents,
            "tool_result",
            {
                "toolName": "read",
                "input": {"path": "x.py"},
                "content": [{"type": "text", "text": "x"}],
                "isError": False,
            },
            session_dir=sd2,
            state_dir=tmp_path / "state2",
            cwd=tmp_path,
            env={"PI_SESSION_ID": PI_SESSION},
            hook_name="deliver_documents_on_post_tool",
        )
        tool_hits = fired(tool_out)
        assert len(tool_hits) == 1
        assert tool_hits[0][2] is not None
        assert "Plan" in tool_hits[0][2]["additionalContext"]

    def test_backfill_documents_scans_pi_v3_transcript(self, tmp_path: Path) -> None:
        sd = tmp_path / "s"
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
                "sessionFile": str(transcript),
            },
            session_dir=sd,
            state_dir=tmp_path / "state",
            cwd=tmp_path,
            env={"PI_SESSION_ID": PI_SESSION},
            hook_name="backfill_documents",
        )

        state = SessionStore(sd).load(documents.CreatedDocuments)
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

        _, _, outcomes = dispatch_pi(
            session_warm,
            "session_start",
            {"reason": "startup"},
            session_dir=tmp_path / "s",
            state_dir=tmp_path / "state",
            cwd=tmp_path,
            env={"PI_SESSION_ID": PI_SESSION},
        )
        assert fired(outcomes) == []
        assert calls == [(["/fake/bin/ccx", "--version"], {"timeout": 10, "throw": False})]

        entry = module_entries(session_warm, Event.SessionStart)[0]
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


class TestPiAgentCoreTools:
    def test_webfetch_steers_remote_and_allows_localhost(self, tmp_path: Path) -> None:
        _, _, remote = dispatch_pi(
            web_guards,
            "tool_call",
            {"toolName": "WebFetch", "input": {"url": "https://docs.example.com/en/guide"}, "sessionId": PI_SESSION},
            session_dir=tmp_path / "s1",
            state_dir=tmp_path / "state",
            cwd=tmp_path,
        )
        remote_hits = fired(remote)
        assert len(remote_hits) == 1
        assert remote_hits[0][1].action is Action.warn
        assert remote_hits[0][2] is not None
        assert "ccx web outline" in remote_hits[0][2]["additionalContext"]

        _, _, local = dispatch_pi(
            web_guards,
            "tool_call",
            {"toolName": "WebFetch", "input": {"url": "http://localhost:3000/health"}, "sessionId": PI_SESSION},
            session_dir=tmp_path / "s2",
            state_dir=tmp_path / "state",
            cwd=tmp_path,
        )
        assert fired(local) == []
