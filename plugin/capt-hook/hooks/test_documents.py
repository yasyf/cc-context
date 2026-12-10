"""Tests for created-document recording, backfill, Jev picking, and post-compaction delivery."""

from __future__ import annotations

import json
import os
from datetime import UTC, datetime, timedelta
from pathlib import Path
from typing import Any

import pytest
from captain_hook import Action, Event, Input
from captain_hook.app import _state
from captain_hook.conditions import matches_conditions
from captain_hook.context import HookContext
from captain_hook.events import PostToolUseEvent, PreCompactEvent, SessionStartEvent, UserPromptSubmitEvent
from captain_hook.session import SessionStore
from captain_hook.testing.helpers import fixture_file, input_to_event, stubbed_commands
from spawnllm import Binary, BinaryAnswer, Decision

from hooks.documents import (
    COMPACT_DECIDE_TIMEOUT,
    DOCUMENT_PICK_CAP,
    FALLBACK_DOCUMENT_CAP,
    CreatedDocument,
    CreatedDocuments,
    DocumentPick,
    NeedsDocumentsBackfill,
    PendingDocumentPick,
    backfill_documents,
    deliver_documents_on_compact,
    deliver_documents_on_post_tool,
    deliver_documents_on_prompt,
    extract_title,
    mark_pending_document_pick,
    record_documents,
    select_compact_documents,
)

SESSION_ID = "bb6d16c8-1111-4222-8333-444455556666"


@pytest.fixture(autouse=True)
def non_headless_env(monkeypatch: pytest.MonkeyPatch) -> None:
    monkeypatch.delenv("CLAUDE_CODE_ENTRYPOINT", raising=False)


def make_ctx(session_dir: Path) -> HookContext:
    return HookContext(session=SessionStore(session_dir), transcript=None, settings=None)


def post_event(
    tool: str,
    tool_input: dict[str, Any],
    session_dir: Path,
    *,
    agent_id: str | None = None,
    session_id: str = SESSION_ID,
    transcript_path: Path | None = None,
) -> PostToolUseEvent:
    raw: dict[str, Any] = {
        "tool_name": tool,
        "tool_input": tool_input,
        "session_id": session_id,
    }
    if agent_id is not None:
        raw["agent_id"] = agent_id
    if transcript_path is not None:
        raw["transcript_path"] = str(transcript_path)
    return PostToolUseEvent(_raw=raw, ctx=make_ctx(session_dir))


def session_start_event(
    session_dir: Path,
    *,
    source: str = "compact",
    agent_id: str | None = None,
    session_id: str = SESSION_ID,
) -> SessionStartEvent:
    raw: dict[str, Any] = {"source": source, "session_id": session_id}
    if agent_id is not None:
        raw["agent_id"] = agent_id
    return SessionStartEvent(_raw=raw, ctx=make_ctx(session_dir))


def prompt_event(
    session_dir: Path,
    *,
    prompt: str = "continue",
    agent_id: str | None = None,
    session_id: str = SESSION_ID,
) -> UserPromptSubmitEvent:
    raw: dict[str, Any] = {"prompt": prompt, "session_id": session_id}
    if agent_id is not None:
        raw["agent_id"] = agent_id
    return UserPromptSubmitEvent(_raw=raw, ctx=make_ctx(session_dir))


def precompact_event(
    session_dir: Path,
    *,
    agent_id: str | None = None,
    session_id: str = SESSION_ID,
) -> PreCompactEvent:
    raw: dict[str, Any] = {"trigger": "auto", "session_id": session_id}
    if agent_id is not None:
        raw["agent_id"] = agent_id
    return PreCompactEvent(_raw=raw, ctx=make_ctx(session_dir))


def sample_doc(path: str, *, offset_minutes: int = 0, title: str = "Doc", recorded: bool = True) -> CreatedDocument:
    base = datetime(2026, 12, 9, 18, 0, tzinfo=UTC)
    return CreatedDocument(
        path=path,
        modified=base + timedelta(minutes=offset_minutes),
        title=title,
        recorded=recorded,
    )


def ledger_commands(rows: list[dict[str, Any]], *, ledger_id: str = "led-1") -> dict[str, str]:
    return {
        "cc-notes ledger list": json.dumps([{"id": ledger_id}]),
        "cc-notes ledger show": json.dumps({"rows": rows}),
    }


def hook_spec(name: str):
    return next(h.spec for h in _state.hooks if h.name == name)


class TestTitleExtraction:
    def test_frontmatter_description_wins(self, tmp_path: Path) -> None:
        doc = tmp_path / "plan.md"
        doc.write_text("---\ntitle: Ignored\ndescription: Frontmatter   summary\n---\n# Heading\n")
        assert extract_title(doc) == "Frontmatter summary"

    def test_frontmatter_folded_description(self, tmp_path: Path) -> None:
        doc = tmp_path / "plan.md"
        doc.write_text("---\ndescription: >\n  First line\n  second line\n---\n# Heading\n")
        assert extract_title(doc) == "First line second line"

    def test_falls_back_to_first_heading_after_frontmatter(self, tmp_path: Path) -> None:
        doc = tmp_path / "plan.md"
        doc.write_text("---\nauthor: yasyf\n---\n\n  ###   Real   Heading  \nbody\n")
        assert extract_title(doc) == "Real Heading"

    def test_clips_to_80_chars_with_ellipsis(self, tmp_path: Path) -> None:
        doc = tmp_path / "long.md"
        doc.write_text("# " + "a" * 95 + "\n")
        title = extract_title(doc)
        assert len(title) == 80
        assert title == "a" * 79 + "…"


class TestWriters:
    def test_write_and_edit_update_modified_and_title(self, tmp_path: Path) -> None:
        sd = tmp_path / "s"
        doc = tmp_path / "docs" / "plan.md"
        doc.parent.mkdir()
        doc.write_text("# Initial   Plan\n")
        t1 = 1_765_300_000.0
        os.utime(doc, (t1, t1))

        record_documents(post_event("Write", {"file_path": str(doc)}, sd))
        saved = SessionStore(sd).load(CreatedDocuments)
        assert len(saved.documents) == 1
        assert saved.documents[0].path == str(doc)
        assert saved.documents[0].title == "Initial Plan"
        assert saved.documents[0].modified == datetime.fromtimestamp(t1, UTC)
        assert saved.documents[0].recorded is True
        assert saved.started is not None

        doc.write_text("---\ndescription: Updated plan\n---\n# Body\n")
        t2 = t1 + 120.0
        os.utime(doc, (t2, t2))
        record_documents(post_event("Edit", {"file_path": str(doc)}, sd))

        updated = SessionStore(sd).load(CreatedDocuments)
        assert len(updated.documents) == 1
        assert updated.documents[0].title == "Updated plan"
        assert updated.documents[0].modified == datetime.fromtimestamp(t2, UTC)
        assert updated.documents[0].recorded is True

    def test_bash_literal_target_recorded(self, tmp_path: Path) -> None:
        sd = tmp_path / "s"
        doc = tmp_path / "brief.md"
        doc.write_text("# Bash Brief\n")

        record_documents(post_event("Bash", {"command": f"cat <<'EOF' > {doc}\n# Bash Brief\nEOF"}, sd))
        saved = SessionStore(sd).load(CreatedDocuments)
        assert len(saved.documents) == 1
        assert saved.documents[0].path == str(doc)
        assert saved.documents[0].title == "Bash Brief"
        assert saved.documents[0].recorded is True

    def test_bash_variable_target_found_by_sweep_and_recorded_preserved(self, tmp_path: Path) -> None:
        sd = tmp_path / "s"
        docs_dir = tmp_path / "notes"
        docs_dir.mkdir()

        preexisting = docs_dir / "old.md"
        preexisting.write_text("# Preexisting\n")
        old_ts = datetime.now(UTC).timestamp() - 3600
        os.utime(preexisting, (old_ts, old_ts))

        seed = docs_dir / "seed.md"
        seed.write_text("# Seed\n")
        seed_ts = datetime.now(UTC).timestamp()
        os.utime(seed, (seed_ts, seed_ts))
        record_documents(post_event("Write", {"file_path": str(seed)}, sd))

        swept = docs_dir / "var_written.MD"
        swept.write_text("# From Variable\n")
        later_ts = seed_ts + 5
        os.utime(swept, (later_ts, later_ts))
        record_documents(post_event("Bash", {"command": 'echo "# From Variable" > "$d/var_written.MD"'}, sd))

        state = SessionStore(sd).load(CreatedDocuments)
        by_path = {d.path: d for d in state.documents}
        assert str(preexisting) not in by_path
        assert by_path[str(seed)].recorded is True
        assert by_path[str(swept)].recorded is False
        assert by_path[str(swept)].title == "From Variable"

        seed.write_text("# Seed Rewritten By Shell\n")
        newer_ts = later_ts + 10
        os.utime(seed, (newer_ts, newer_ts))
        record_documents(post_event("Bash", {"command": 'echo "# Seed Rewritten By Shell" > "$d/seed.md"'}, sd))

        after_sweep = {d.path: d for d in SessionStore(sd).load(CreatedDocuments).documents}
        assert after_sweep[str(seed)].title == "Seed Rewritten By Shell"
        assert after_sweep[str(seed)].modified == datetime.fromtimestamp(newer_ts, UTC)
        assert after_sweep[str(seed)].recorded is True

        swept.write_text("# Edited Directly\n")
        record_documents(post_event("Edit", {"file_path": str(swept)}, sd))
        after_edit = {d.path: d for d in SessionStore(sd).load(CreatedDocuments).documents}
        assert after_edit[str(swept)].recorded is True
        assert after_edit[str(swept)].title == "Edited Directly"

    def test_subagent_write_ignored(self, tmp_path: Path) -> None:
        sd = tmp_path / "s"
        doc = tmp_path / "sub.md"
        doc.write_text("# Subagent Doc\n")
        evt = post_event("Write", {"file_path": str(doc)}, sd, agent_id="lane-1")

        assert not matches_conditions(hook_spec("record_documents"), evt)
        record_documents(evt)
        assert SessionStore(sd).load(CreatedDocuments).documents == []


class TestBackfill:
    def test_backfill_scans_root_skips_sidechain_and_sweeps(self, tmp_path: Path) -> None:
        sd = tmp_path / "s"
        docs_dir = tmp_path / "briefs"
        docs_dir.mkdir()

        t_early = datetime(2026, 12, 9, 17, 0, tzinfo=UTC)
        t_late = datetime(2026, 12, 9, 17, 30, tzinfo=UTC)

        older = docs_dir / "before.md"
        older.write_text("# Before Session\n")
        os.utime(older, (t_early.timestamp() - 600, t_early.timestamp() - 600))

        written = docs_dir / "written.md"
        written.write_text("# Written\n")
        os.utime(written, (t_early.timestamp(), t_early.timestamp()))

        side_dir = tmp_path / "side"
        side_dir.mkdir()
        sidechain = side_dir / "sidechain.md"
        sidechain.write_text("# Sidechain\n")
        os.utime(sidechain, (t_late.timestamp(), t_late.timestamp()))

        shell_var = docs_dir / "via_var.md"
        shell_var.write_text("# Via Var\n")
        os.utime(shell_var, (t_late.timestamp(), t_late.timestamp()))

        transcript = fixture_file(
            [
                {
                    "type": "assistant",
                    "timestamp": t_early.isoformat(),
                    "isSidechain": False,
                    "message": {
                        "role": "assistant",
                        "content": [
                            {"type": "tool_use", "id": "tu1", "name": "Write", "input": {"file_path": str(written)}}
                        ],
                    },
                },
                {
                    "type": "assistant",
                    "timestamp": (t_early - timedelta(minutes=10)).isoformat(),
                    "isSidechain": True,
                    "message": {
                        "role": "assistant",
                        "content": [
                            {"type": "tool_use", "id": "tu2", "name": "Write", "input": {"file_path": str(sidechain)}}
                        ],
                    },
                },
            ]
        )

        evt = post_event("Read", {"file_path": "m.py"}, sd, transcript_path=transcript)
        assert NeedsDocumentsBackfill().check(evt) is True

        backfill_documents(evt)
        state = SessionStore(sd).load(CreatedDocuments)
        assert state.backfilled is True
        assert state.started == t_early
        assert NeedsDocumentsBackfill().check(evt) is False

        by_path = {d.path: d for d in state.documents}
        assert set(by_path) == {str(written), str(shell_var)}
        assert by_path[str(written)].recorded is True
        assert by_path[str(shell_var)].recorded is False


class TestJevPick:
    def test_empty_documents_saves_nothing(self, tmp_path: Path) -> None:
        inp = Input(
            state=[CreatedDocuments()],
            decide={"error": AssertionError("empty docs must not call decide")},
        )
        evt = input_to_event(Event.PreCompact, inp)
        select_compact_documents(evt)
        pick = evt.ctx.s.load(DocumentPick)
        assert pick.done is False
        assert pick.outcome is None

    def test_picked_outcome_and_closed_commitments_excluded(self) -> None:
        docs = [
            sample_doc("/tmp/briefs/auth.md", offset_minutes=10, title="Auth rollout"),
            sample_doc("/tmp/briefs/misc.md", offset_minutes=20, title="Scratch notes"),
        ]
        inp = Input(
            state=[CreatedDocuments(documents=docs)],
            decide={
                "d0": BinaryAnswer(p_yes=0.85, confidence=0.9),
                "d1": BinaryAnswer(p_yes=0.69, confidence=0.9),
            },
        )
        evt = input_to_event(Event.PreCompact, inp)
        cmds = ledger_commands(
            [
                {"key": "zeta", "fields": {"status": "open"}},
                {"key": "alpha", "fields": {"status": ""}},
                {"key": "closed-done", "fields": {"status": "done"}},
                {"key": "closed-dropped", "fields": {"status": "dropped"}},
            ]
        )
        with stubbed_commands(cmds):
            select_compact_documents(evt)

        pick = evt.ctx.s.load(DocumentPick)
        assert pick.done is True
        assert pick.delivered is False
        assert pick.outcome == "picked"
        assert pick.total == 2
        assert pick.picks == ["/tmp/briefs/auth.md"]

    def test_none_outcome_distinct_from_no_answer(self) -> None:
        docs = [sample_doc("/tmp/briefs/misc.md", title="Scratch")]
        inp = Input(
            state=[CreatedDocuments(documents=docs)],
            decide={"d0": BinaryAnswer(p_yes=0.2, confidence=0.95)},
        )
        evt = input_to_event(Event.PreCompact, inp)
        with stubbed_commands(ledger_commands([{"key": "ship", "fields": {"status": "open"}}])):
            select_compact_documents(evt)

        pick = evt.ctx.s.load(DocumentPick)
        assert pick.done is True
        assert pick.outcome == "none"
        assert pick.picks == []
        assert pick.total == 1

    def test_no_answer_outcome_on_decide_timeout(self) -> None:
        docs = [sample_doc("/tmp/briefs/auth.md", title="Auth")]
        inp = Input(
            state=[CreatedDocuments(documents=docs)],
            decide={"error": TimeoutError("jev timeout")},
        )
        evt = input_to_event(Event.PreCompact, inp)
        with stubbed_commands(ledger_commands([{"key": "auth", "fields": {"status": "open"}}])):
            select_compact_documents(evt)

        pick = evt.ctx.s.load(DocumentPick)
        assert pick.done is True
        assert pick.outcome == "no_answer"
        assert pick.picks == []
        assert pick.total == 1

    @pytest.mark.parametrize(
        "cmds",
        [
            pytest.param({"cc-notes ledger list": "[]"}, id="no_ledgers"),
            pytest.param(
                ledger_commands(
                    [
                        {"key": "done-one", "fields": {"status": "done"}},
                        {"key": "dropped-one", "fields": {"status": "dropped"}},
                    ]
                ),
                id="all_closed",
            ),
        ],
    )
    def test_no_commitments_skips_jev(self, cmds: dict[str, str]) -> None:
        docs = [sample_doc("/tmp/briefs/auth.md", title="Auth")]
        inp = Input(
            state=[CreatedDocuments(documents=docs)],
            decide={"error": AssertionError("no_commitments must not call decide")},
        )
        evt = input_to_event(Event.PreCompact, inp)
        with stubbed_commands(cmds):
            select_compact_documents(evt)

        pick = evt.ctx.s.load(DocumentPick)
        assert pick.done is True
        assert pick.outcome == "no_commitments"
        assert pick.picks == []

    def test_unreadable_commitments_skips_jev(self) -> None:
        docs = [sample_doc("/tmp/briefs/auth.md", title="Auth")]
        inp = Input(
            state=[CreatedDocuments(documents=docs)],
            decide={"error": AssertionError("unreadable must not call decide")},
        )
        evt = input_to_event(Event.PreCompact, inp)
        with stubbed_commands({"cc-notes ledger list": (1, "cc-notes failed")}):
            select_compact_documents(evt)

        pick = evt.ctx.s.load(DocumentPick)
        assert pick.done is True
        assert pick.outcome == "unreadable"
        assert pick.picks == []

    def test_cap_at_12_highest_scoring_documents(self) -> None:
        docs = [sample_doc(f"/tmp/briefs/doc-{i:02d}.md", offset_minutes=i, title=f"Doc {i}") for i in range(15)]
        scores = {f"d{i}": BinaryAnswer(p_yes=0.70 + i * 0.02, confidence=0.9) for i in range(15)}
        inp = Input(state=[CreatedDocuments(documents=docs)], decide=scores)
        evt = input_to_event(Event.PreCompact, inp)
        with stubbed_commands(ledger_commands([{"key": "all", "fields": {"status": "open"}}])):
            select_compact_documents(evt)

        pick = evt.ctx.s.load(DocumentPick)
        assert pick.outcome == "picked"
        assert len(pick.picks) == DOCUMENT_PICK_CAP
        expected_top = [f"/tmp/briefs/doc-{i:02d}.md" for i in range(14, 2, -1)]
        assert pick.picks == expected_top

    def test_request_shape_and_telemetry(self) -> None:
        docs = [
            sample_doc("/tmp/lanes/auth.md", title="Auth architecture"),
            sample_doc("/tmp/notes/rollout.md", title="Rollout steps"),
        ]
        evt = input_to_event(Event.PreCompact, Input(state=[CreatedDocuments(documents=docs)]))
        captured: dict[str, Any] = {}

        def fake_decide(state: Any, questions: Any, **kwargs: Any) -> Decision:
            captured["state"] = state
            captured["questions"] = questions
            captured["kwargs"] = kwargs
            return Decision(
                answers={
                    "d0": BinaryAnswer(p_yes=0.91, confidence=0.95),
                    "d1": BinaryAnswer(p_yes=0.20, confidence=0.95),
                },
                model="jev-fast",
                input_tokens=7628,
                latency_ms=151.0,
            )

        evt.ctx.decide = fake_decide
        cmds = ledger_commands(
            [
                {"key": "zeta", "fields": {"status": "open", "words": "owner secret text"}},
                {"key": "alpha", "fields": {"status": "open"}},
                {"key": "finished", "fields": {"status": "done"}},
            ]
        )
        with stubbed_commands(cmds):
            select_compact_documents(evt)

        assert captured["state"] == {"open_commitments": ["alpha", "zeta"]}
        assert captured["kwargs"]["timeout"] == COMPACT_DECIDE_TIMEOUT
        questions = captured["questions"]
        assert list(questions) == ["d0", "d1"]
        assert isinstance(questions["d0"], Binary)
        assert questions["d0"].instructions == (
            'Is the document `lanes/auth.md`, "Auth architecture", about one of the open commitments?'
        )
        assert questions["d0"].yes is None and questions["d0"].no is None
        assert isinstance(questions["d1"], Binary)
        assert questions["d1"].instructions == (
            'Is the document `notes/rollout.md`, "Rollout steps", about one of the open commitments?'
        )
        assert questions["d1"].yes is None and questions["d1"].no is None

        pick = evt.ctx.s.load(DocumentPick)
        assert pick.latency_ms == 151.0
        assert pick.input_tokens == 7628
        assert pick.picks == ["/tmp/lanes/auth.md"]

    def test_headless_and_subagent_skip_pick(self, monkeypatch: pytest.MonkeyPatch) -> None:
        docs = [sample_doc("/tmp/briefs/auth.md", title="Auth")]
        monkeypatch.setenv("CLAUDE_CODE_ENTRYPOINT", "sdk-cli")
        evt = input_to_event(
            Event.PreCompact,
            Input(state=[CreatedDocuments(documents=docs)], decide={"error": AssertionError("headless reached decide")}),
        )
        mark_pending_document_pick(evt)
        select_compact_documents(evt)
        assert evt.ctx.s.load(DocumentPick).done is False

    def test_stale_generation_not_overwritten(self, tmp_path: Path) -> None:
        sd = tmp_path / "s"
        store = SessionStore(sd)
        store[CreatedDocuments].set(CreatedDocuments(documents=[sample_doc("/tmp/briefs/auth.md", title="Auth")]))
        mark_pending_document_pick(precompact_event(sd))
        assert store.load(DocumentPick).generation == 1

        evt = precompact_event(sd)

        def bumping_decide(*_args: Any, **_kwargs: Any) -> Decision:
            mark_pending_document_pick(precompact_event(sd))
            return Decision(
                answers={"d0": BinaryAnswer(p_yes=0.95, confidence=0.95)},
                model="jev-fast",
                input_tokens=100,
                latency_ms=50.0,
            )

        evt.ctx.decide = bumping_decide
        with stubbed_commands(ledger_commands([{"key": "auth", "fields": {"status": "open"}}])):
            select_compact_documents(evt)

        pick = store.load(DocumentPick)
        assert pick.generation == 2
        assert pick.done is False


class TestDelivery:
    def test_session_start_delivers_once_and_blocks_double_delivery(self, tmp_path: Path) -> None:
        sd = tmp_path / "s"
        store = SessionStore(sd)
        docs = [
            sample_doc("/tmp/briefs/older.md", offset_minutes=1, title="Older brief"),
            sample_doc("/tmp/briefs/newer.md", offset_minutes=10, title="Newer brief"),
            sample_doc("/tmp/other/unpicked.md", offset_minutes=20, title="Unpicked"),
        ]
        store[CreatedDocuments].set(CreatedDocuments(documents=docs))
        store[DocumentPick].set(
            DocumentPick(
                generation=1,
                done=True,
                delivered=False,
                total=3,
                picks=["/tmp/briefs/older.md", "/tmp/briefs/newer.md"],
                outcome="picked",
            )
        )

        result = deliver_documents_on_compact(session_start_event(sd, source="compact"))
        assert result is not None
        assert result.action is Action.warn
        msg = result.message
        assert (
            f"Markdown files this session wrote that Jev tied to open commitments (2 of 3), newest first; "
            f"reopen any that holds pending work. `list_created_documents` (ccx MCP, session {SESSION_ID}) "
            f"or `ccx session docs {SESSION_ID}` lists all 3."
        ) in msg
        assert msg.index("newer.md") < msg.index("older.md")
        assert "unpicked.md" not in msg
        assert store.load(DocumentPick).delivered is True

        assert deliver_documents_on_compact(session_start_event(sd, source="compact")) is None
        assert PendingDocumentPick().check(post_event("Read", {"file_path": "a.py"}, sd)) is False
        assert PendingDocumentPick().check(prompt_event(sd)) is False
        assert deliver_documents_on_post_tool(post_event("Read", {"file_path": "a.py"}, sd)) is None
        assert deliver_documents_on_prompt(prompt_event(sd)) is None

    def test_deferred_delivery_via_post_tool_use(self, tmp_path: Path) -> None:
        sd = tmp_path / "s"
        store = SessionStore(sd)
        store[CreatedDocuments].set(CreatedDocuments(documents=[sample_doc("/tmp/briefs/a.md", title="Alpha")]))
        store[DocumentPick].set(DocumentPick(generation=1, done=False, delivered=False, total=1))

        assert deliver_documents_on_compact(session_start_event(sd, source="compact")) is None
        assert PendingDocumentPick().check(post_event("Read", {"file_path": "x.py"}, sd)) is False

        store[DocumentPick].set(
            DocumentPick(generation=1, done=True, delivered=False, total=1, picks=["/tmp/briefs/a.md"], outcome="picked")
        )
        post = post_event("Read", {"file_path": "x.py"}, sd)
        assert PendingDocumentPick().check(post) is True

        result = deliver_documents_on_post_tool(post)
        assert result is not None
        assert "Alpha" in result.message
        assert PendingDocumentPick().check(post) is False
        assert deliver_documents_on_prompt(prompt_event(sd)) is None

    def test_deferred_delivery_via_user_prompt_submit(self, tmp_path: Path) -> None:
        sd = tmp_path / "s"
        store = SessionStore(sd)
        store[CreatedDocuments].set(CreatedDocuments(documents=[sample_doc("/tmp/briefs/a.md", title="Alpha")]))
        store[DocumentPick].set(DocumentPick(generation=1, done=True, delivered=False, total=1, outcome="none"))

        evt = prompt_event(sd)
        assert PendingDocumentPick().check(evt) is True
        result = deliver_documents_on_prompt(evt)
        assert result is not None
        assert (
            f"Jev tied none of the 1 markdown files this session wrote to an open commitment; "
            f"`list_created_documents` (ccx MCP, session {SESSION_ID}) or `ccx session docs {SESSION_ID}` lists them."
        ) in result.message
        assert "/tmp/briefs/" not in result.message
        assert PendingDocumentPick().check(evt) is False
        assert deliver_documents_on_post_tool(post_event("Read", {"file_path": "x.py"}, sd)) is None

    @pytest.mark.parametrize(
        ("outcome", "expected_prefix"),
        [
            pytest.param(
                "no_answer",
                "Jev gave no answer, so these are the newest 8 of 10 markdown files this session wrote;",
                id="no_answer",
            ),
            pytest.param(
                "no_commitments",
                "This session has no open commitments to judge against, so these are the newest 8 of 10 markdown files it wrote;",
                id="no_commitments",
            ),
            pytest.param(
                "unreadable",
                "The session's commitments could not be read, so these are the newest 8 of 10 markdown files it wrote;",
                id="unreadable",
            ),
        ],
    )
    def test_fallback_outcomes_show_newest_8(self, tmp_path: Path, outcome: str, expected_prefix: str) -> None:
        sd = tmp_path / "s"
        store = SessionStore(sd)
        docs = [sample_doc(f"/tmp/briefs/doc-{i:02d}.md", offset_minutes=i, title=f"Doc {i}") for i in range(10)]
        store[CreatedDocuments].set(CreatedDocuments(documents=docs))
        store[DocumentPick].set(DocumentPick(generation=1, done=True, delivered=False, total=10, outcome=outcome))

        result = deliver_documents_on_compact(session_start_event(sd, source="compact"))
        assert result is not None
        msg = result.message
        assert expected_prefix in msg
        assert f"`list_created_documents` (ccx MCP, session {SESSION_ID}) or `ccx session docs {SESSION_ID}` lists all 10." in msg
        for i in range(2, 10):
            assert f"doc-{i:02d}.md" in msg
        assert "doc-00.md" not in msg
        assert "doc-01.md" not in msg
        assert len([ln for ln in msg.splitlines() if ln.startswith("  doc-")]) == FALLBACK_DOCUMENT_CAP

    def test_delivery_makes_no_file_or_cli_reads(self, tmp_path: Path, monkeypatch: pytest.MonkeyPatch) -> None:
        sd = tmp_path / "s"
        docs_dir = tmp_path / "briefs"
        docs_dir.mkdir()
        disk_file = docs_dir / "auth.md"
        disk_file.write_text("# Disk Title Must Not Be Read\n")

        store = SessionStore(sd)
        store[CreatedDocuments].set(
            CreatedDocuments(documents=[sample_doc(str(disk_file), title="Saved Title Only")])
        )
        store[DocumentPick].set(
            DocumentPick(
                generation=1,
                done=True,
                delivered=False,
                total=1,
                picks=[str(disk_file)],
                outcome="picked",
            )
        )

        sd_prefix = os.path.realpath(sd) + os.sep
        real_open = Path.open
        real_read_text = Path.read_text
        real_stat = Path.stat

        def in_session_dir(path: Path) -> bool:
            resolved = os.path.realpath(path)
            return resolved == sd_prefix[:-1] or resolved.startswith(sd_prefix)

        def guarded_open(self: Path, *args: Any, **kwargs: Any):
            if not in_session_dir(self):
                raise AssertionError(f"unexpected file open: {self}")
            return real_open(self, *args, **kwargs)

        def guarded_read_text(self: Path, *args: Any, **kwargs: Any):
            if not in_session_dir(self):
                raise AssertionError(f"unexpected read_text: {self}")
            return real_read_text(self, *args, **kwargs)

        def guarded_stat(self: Path, *args: Any, **kwargs: Any):
            if not in_session_dir(self):
                raise AssertionError(f"unexpected stat: {self}")
            return real_stat(self, *args, **kwargs)

        def fail_scandir(path: Any):
            raise AssertionError(f"unexpected scandir: {path}")

        monkeypatch.setattr(Path, "open", guarded_open)
        monkeypatch.setattr(Path, "read_text", guarded_read_text)
        monkeypatch.setattr(Path, "stat", guarded_stat)
        monkeypatch.setattr(os, "scandir", fail_scandir)

        result = deliver_documents_on_compact(session_start_event(sd, source="compact"))
        assert result is not None
        assert "Saved Title Only" in result.message
        assert "Disk Title Must Not Be Read" not in result.message
