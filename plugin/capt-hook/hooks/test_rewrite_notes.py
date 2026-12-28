"""Tests for silent automatic rewrites and once-per-session needed notes.

Run from the repo root with ``plugin/capt-hook`` on the path::

    PYTHONPATH=plugin/capt-hook uv run --no-project --with capt-hook --with pytest \\
        python -m pytest plugin/capt-hook/hooks/test_rewrite_notes.py
"""

from __future__ import annotations

from pathlib import Path

import pytest
from captain_hook import Rewritten, WalkContext
from captain_hook.app import _state
from captain_hook.context import HookContext
from captain_hook.events import PreToolUseEvent
from captain_hook.session import SessionStore
from captain_hook.util.shell import plain_words
from conftest import FILES_WITH_MATCHES_HELP, probe

from hooks import common, grep_guards, json_guards, rebase_rewrites, rg_guards, search_common, sed_rewrites
from hooks.common import MAX_NOTE_BYTES, first_sight, once_note, rewrote_note

SED = "sed -n 10,40p f.go"
FORMAT = "kubectl get pods -o json"


def bash(command: str, session_dir: Path, *, agent_id: str | None = None) -> PreToolUseEvent:
    raw: dict[str, object] = {"tool_name": "Bash", "tool_input": {"command": command}}
    if agent_id is not None:
        raw["agent_id"] = agent_id
    return PreToolUseEvent(
        _raw=raw, ctx=HookContext(session=SessionStore(session_dir), transcript=None, settings=None)
    )


def registered_handler(target: object):
    return next(
        h.handler
        for h in _state.hooks
        if h.handler and target in (cell.cell_contents for cell in h.handler.__closure__ or ())
    )


@pytest.fixture
def sed_hook(monkeypatch: pytest.MonkeyPatch):
    monkeypatch.setattr(sed_rewrites, "ccx_bin", lambda: "ccx")
    return registered_handler(sed_rewrites.sed_to)


@pytest.fixture
def format_hook(monkeypatch: pytest.MonkeyPatch):
    monkeypatch.setattr(json_guards, "ccx_bin", lambda: "ccx")
    return registered_handler(json_guards.wrap_json)


def test_automatic_rewrites_are_silent_across_repeat_subagent_and_fresh_session(
    sed_hook, format_hook, tmp_path: Path
) -> None:
    events = [
        (tmp_path / "a", None),
        (tmp_path / "a", None),
        (tmp_path / "a", "agent-a"),
        (tmp_path / "b", None),
    ]
    for session_dir, agent_id in events:
        sed_res = sed_hook(bash(SED, session_dir, agent_id=agent_id))
        assert sed_res.updated_input["command"] == "ccx code read f.go --section 10-40"
        assert sed_res.note is None

        fmt_res = format_hook(bash(FORMAT, session_dir, agent_id=agent_id))
        assert fmt_res.updated_input["command"] == "ccx format -- kubectl get pods -o json"
        assert fmt_res.note is None


def test_rewrote_note_is_silent(tmp_path: Path) -> None:
    format_note = rewrote_note("ccx format -- <cmd>", "same data, re-encoded to its leanest shape")
    cat_note = rewrote_note("ccx code read --full", "same content")
    assert [
        format_note(bash("ls", tmp_path / "a")),
        format_note(bash("ls", tmp_path / "a")),
        cat_note(bash("ls", tmp_path / "b")),
    ] == [None, None, None]


def test_visit_rewrites_emit_no_note(monkeypatch: pytest.MonkeyPatch, tmp_path: Path) -> None:
    monkeypatch.setattr(search_common, "ccx_bin", lambda: "ccx")
    monkeypatch.setattr(common, "ccx_bin", lambda: "ccx")
    monkeypatch.setattr(rebase_rewrites, "ccx_bin", lambda: "ccx")
    monkeypatch.setattr(rebase_rewrites, "shallow_clone", lambda _cwd: True)
    probe(monkeypatch, f"{FILES_WITH_MATCHES_HELP} shallow clone")

    for command, visit, expected in (
        ("grep -rn foo", grep_guards.grep_visit, "ccx code grep foo"),
        ("rg foo", rg_guards.rg_visit, "ccx code grep foo"),
        ("git rebase origin/main", rebase_rewrites.rebase_visit, "ccx vcs rebase -- origin/main"),
    ):
        evt = bash(command, tmp_path)
        occ = evt.cmd.line.occurrences[0]
        ctx = WalkContext(cwd=tmp_path, plain_words=plain_words(occ.command.raw), spliceable=True)
        result = visit(evt, occ, ctx)
        assert isinstance(result, Rewritten)
        assert result.text == expected
        assert result.note is None


def test_needed_note_shows_once_per_session_and_resets_in_fresh_session(tmp_path: Path) -> None:
    note = "Dropped the pipe after `ccx vcs ship`, which would mask its exit status."
    emit = once_note(note)

    first = emit(bash("ls", tmp_path / "a"))
    assert first == note
    assert 0 < len(first.encode("utf-8")) <= MAX_NOTE_BYTES
    assert emit(bash("ls", tmp_path / "a")) is None
    assert emit(bash("ls", tmp_path / "a", agent_id="agent-a")) is None

    other = first_sight(bash("ls", tmp_path / "a"), "other")
    assert other == "other"
    assert first_sight(bash("ls", tmp_path / "a"), "other") is None

    fresh = emit(bash("ls", tmp_path / "b"))
    assert fresh == note
    assert 0 < len(fresh.encode("utf-8")) <= MAX_NOTE_BYTES
    assert emit(bash("ls", tmp_path / "b")) is None
