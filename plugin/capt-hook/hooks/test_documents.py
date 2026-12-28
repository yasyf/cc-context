"""Tests for created-document recording, backfill, and post-compaction summary."""

from __future__ import annotations

import os
from datetime import UTC, datetime, timedelta
from pathlib import Path
from typing import Any

import pytest
from captain_hook import Action
from captain_hook.app import _state
from captain_hook.conditions import matches_conditions
from captain_hook.context import HookContext
from captain_hook.events import PostToolUseEvent, SessionStartEvent
from captain_hook.session import SessionStore
from captain_hook.testing.helpers import fixture_file

from hooks.documents import (
    CreatedDocument,
    CreatedDocuments,
    NeedsDocumentsBackfill,
    backfill_documents,
    deliver_documents_on_compact,
    extract_title,
    record_documents,
)

SESSION_ID = "bb6d16c8-1111-4222-8333-444455556666"
SUMMARY_BYTE_BOUND = 200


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


def sample_doc(path: str, *, offset_minutes: int = 0, title: str = "Doc", recorded: bool = True) -> CreatedDocument:
    base = datetime(2026, 12, 9, 18, 0, tzinfo=UTC)
    return CreatedDocument(
        path=path,
        modified=base + timedelta(minutes=offset_minutes),
        title=title,
        recorded=recorded,
    )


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


class TestDelivery:
    @pytest.mark.parametrize(
        ("count", "expected_noun"),
        [
            pytest.param(1, "markdown document", id="one_document"),
            pytest.param(1000, "markdown documents", id="thousand_documents"),
        ],
    )
    def test_compact_summary_eval_one_line_and_bounded(
        self,
        tmp_path: Path,
        count: int,
        expected_noun: str,
    ) -> None:
        sd = tmp_path / "s"
        docs = [
            sample_doc(
                f"/tmp/briefs/dir-{i % 10}/doc-{i:04d}.md",
                offset_minutes=i,
                title=f"Detailed design document number {i} covering architecture",
            )
            for i in range(count)
        ]
        SessionStore(sd)[CreatedDocuments].set(CreatedDocuments(documents=docs))

        result = deliver_documents_on_compact(session_start_event(sd, source="compact"))
        assert result is not None
        assert result.action is Action.warn
        msg = result.message
        assert "\n" not in msg
        assert "\r" not in msg
        assert len(msg.splitlines()) == 1
        assert "```" not in msg
        assert len(msg.encode("utf-8")) <= SUMMARY_BYTE_BOUND
        assert (
            msg
            == f"{count} {expected_noun} written this session: `ccx session docs {SESSION_ID}` or `list_created_documents`."
        )
        assert "doc-0000.md" not in msg
        assert "Detailed design document" not in msg

    def test_empty_documents_emits_nothing(self, tmp_path: Path) -> None:
        sd = tmp_path / "s"
        assert deliver_documents_on_compact(session_start_event(sd, source="compact")) is None
        SessionStore(sd)[CreatedDocuments].set(CreatedDocuments())
        assert deliver_documents_on_compact(session_start_event(sd, source="compact")) is None

    def test_compact_resume_gating_and_repeated_compaction(self, tmp_path: Path) -> None:
        sd = tmp_path / "s"
        store = SessionStore(sd)
        doc1 = sample_doc("/tmp/briefs/first.md", offset_minutes=1, title="First")
        store[CreatedDocuments].set(CreatedDocuments(documents=[doc1]))

        spec = hook_spec("deliver_documents_on_compact")
        assert matches_conditions(spec, session_start_event(sd, source="startup")) is False
        assert matches_conditions(spec, session_start_event(sd, source="resume")) is False

        sub = session_start_event(sd, source="compact", agent_id="lane-1")
        assert matches_conditions(spec, sub) is False
        assert deliver_documents_on_compact(sub) is None

        compact = session_start_event(sd, source="compact")
        assert matches_conditions(spec, compact) is True
        first = deliver_documents_on_compact(compact)
        assert first is not None
        assert first.message.startswith("1 markdown document written this session:")

        doc2 = sample_doc("/tmp/briefs/second.md", offset_minutes=2, title="Second")
        store[CreatedDocuments].set(CreatedDocuments(documents=[doc1, doc2]))
        second = deliver_documents_on_compact(session_start_event(sd, source="compact"))
        assert second is not None
        assert second.message.startswith("2 markdown documents written this session:")

    def test_delivery_makes_no_file_or_cli_reads(self, tmp_path: Path, monkeypatch: pytest.MonkeyPatch) -> None:
        sd = tmp_path / "s"
        docs_dir = tmp_path / "briefs"
        docs_dir.mkdir()
        disk_file = docs_dir / "auth.md"
        disk_file.write_text("# Disk Title Must Not Be Read\n")

        SessionStore(sd)[CreatedDocuments].set(
            CreatedDocuments(documents=[sample_doc(str(disk_file), title="Saved Title Only")])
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
        assert (
            result.message
            == f"1 markdown document written this session: `ccx session docs {SESSION_ID}` or `list_created_documents`."
        )
        assert "Disk Title Must Not Be Read" not in result.message
