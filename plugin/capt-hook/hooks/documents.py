"""Record markdown documents written by a session, select relevant ones via Jev at compaction, and inject them on resume."""

from __future__ import annotations

import json
import os
import re
import stat
from collections.abc import Iterable, Mapping, Sequence
from datetime import UTC, datetime
from pathlib import Path
from typing import Any, Literal

from captain_hook import (
    Allow,
    BaseHookEvent,
    CustomCondition,
    Event,
    FromSubagent,
    Headless,
    HookResult,
    Input,
    PostToolUseEvent,
    PreCompactEvent,
    SessionStartEvent,
    Tool,
    UserPromptSubmitEvent,
    Warn,
    on,
    session_state,
    tree_lines,
)
from captain_hook.util import reqenv
from cc_transcript.command import parse_command_line
from cc_transcript.models import AssistantEvent, ToolUseBlock
from pydantic import BaseModel, Field
from spawnllm import Binary, BinaryAnswer

from .common import SHELL_TOOLS

WRITE_TOOLS = ("Write", "Edit", "MultiEdit", "StrReplace")
RESUME_SOURCES = frozenset({"compact"})
PI_RESUME_SOURCES = RESUME_SOURCES | {"resume", "fork", "reload"}
CLOSED_COMMITMENT_STATUSES = frozenset({"done", "dropped"})
CC_NOTES_INSTALL_DIRS = (Path("/opt/homebrew/bin"), Path("/usr/local/bin"), Path.home() / ".local" / "bin")
TITLE_CAP = 80
COMPACT_DECIDE_TIMEOUT = 10.0
DOCUMENT_PICK_FLOOR = 0.7
DOCUMENT_PICK_CAP = 12
FALLBACK_DOCUMENT_CAP = 8
YAML_BLOCK_SCALARS = frozenset({"|", ">", "|-", ">-", "|+", ">+"})

PickOutcome = Literal["picked", "none", "no_answer", "no_commitments", "unreadable"]


class CreatedDocument(BaseModel):
    path: str
    modified: datetime
    title: str
    recorded: bool


@session_state
class CreatedDocuments(BaseModel):
    documents: list[CreatedDocument] = Field(default_factory=list)
    started: datetime | None = None
    backfilled: bool = False


@session_state
class DocumentPick(BaseModel):
    generation: int = 0
    done: bool = False
    delivered: bool = False
    total: int = 0
    picks: list[str] = Field(default_factory=list)
    outcome: PickOutcome | None = None
    latency_ms: float = 0.0
    input_tokens: int = 0


def flat_clip(text: str, cap: int) -> str:
    flat = " ".join(text.split())
    return flat if len(flat) <= cap else flat[: cap - 1] + "…"


def local_timestamp(at: datetime) -> str:
    local = at.astimezone()
    zone = local.strftime("%Z") or local.strftime("%z")
    return f"{local:%Y-%m-%d %H:%M} {zone}"


def fence(lines: Sequence[str]) -> str:
    body = "\n".join(lines)
    ticks = max((len(m.group(0)) for m in re.finditer(r"`{3,}", body)), default=2) + 1
    bar = "`" * ticks
    return f"{bar}\n{body}\n{bar}"


def frontmatter_description(lines: Sequence[str]) -> str | None:
    for i, line in enumerate(lines):
        if line.startswith((" ", "\t")):
            continue
        key, sep, rest = line.partition(":")
        if not sep or key.strip() != "description":
            continue
        value = rest.strip()
        if value in YAML_BLOCK_SCALARS:
            parts: list[str] = []
            for cont in lines[i + 1 :]:
                if cont and not cont.startswith((" ", "\t")):
                    break
                if stripped := cont.strip():
                    parts.append(stripped)
            return " ".join(parts) or None
        if len(value) >= 2 and value[0] == value[-1] and value[0] in ('"', "'"):
            return value[1:-1].strip() or None
        parts = [value] if value else []
        for cont in lines[i + 1 :]:
            if not cont.startswith((" ", "\t")):
                break
            if stripped := cont.strip():
                parts.append(stripped)
        return " ".join(parts) or None
    return None


def extract_title(path: Path) -> str:
    try:
        text = path.read_text(encoding="utf-8", errors="replace")
    except OSError:
        return ""
    lines = text.lstrip("\ufeff").splitlines()
    body_start = 0
    if lines and lines[0].strip() == "---":
        close = next((i for i in range(1, len(lines)) if lines[i].strip() == "---"), None)
        if close is not None:
            body_start = close + 1
            if (desc := frontmatter_description(lines[1:close])) is not None:
                return flat_clip(desc, TITLE_CAP)
    for line in lines[body_start:]:
        if stripped := line.lstrip(" #").strip():
            return flat_clip(stripped, TITLE_CAP)
    return ""


def bash_md_target(word: str) -> Path | None:
    if len(word) >= 2 and word[0] == word[-1] and word[0] in ("'", '"'):
        word = word[1:-1]
    if not word.lower().endswith(".md") or "$" in word or "`" in word or not word.startswith(("/", "~/")):
        return None
    return Path(word).expanduser()


def bash_md_targets(command: str) -> list[Path]:
    return [
        path
        for cmd in parse_command_line(command).commands
        for word in (
            *(r.target for r in cmd.redirects if r.op in (">", ">>")),
            *(arg for arg in cmd.args if cmd.executable == "tee" and not arg.startswith("-")),
        )
        if (path := bash_md_target(word)) is not None
    ]


def md_targets(name: str, tool_input: Mapping[str, Any]) -> list[Path]:
    if name in WRITE_TOOLS:
        path = str(tool_input.get("file_path") or tool_input.get("path") or "")
        return [Path(path)] if path.lower().endswith(".md") else []
    if name in SHELL_TOOLS:
        return bash_md_targets(str(tool_input.get("command") or ""))
    return []


def read_document(path: Path, *, recorded: bool) -> CreatedDocument | None:
    try:
        st = path.stat()
    except OSError:
        return None
    if not stat.S_ISREG(st.st_mode):
        return None
    return CreatedDocument(
        path=str(path),
        modified=datetime.fromtimestamp(st.st_mtime, UTC),
        title=extract_title(path),
        recorded=recorded,
    )


def merge_documents(state: CreatedDocuments, entries: Sequence[CreatedDocument], *, force: bool = False) -> None:
    by_path = {doc.path: i for i, doc in enumerate(state.documents)}
    for entry in entries:
        idx = by_path.get(entry.path)
        if idx is None:
            by_path[entry.path] = len(state.documents)
            state.documents.append(entry)
            continue
        prev = state.documents[idx]
        recorded = prev.recorded or entry.recorded
        if force or entry.modified > prev.modified:
            state.documents[idx] = CreatedDocument(
                path=entry.path,
                modified=entry.modified,
                title=entry.title,
                recorded=recorded,
            )
        elif recorded and not prev.recorded:
            state.documents[idx] = prev.model_copy(update={"recorded": True})


def sweep_directories(
    directories: Iterable[Path],
    started: datetime,
    existing: Mapping[str, CreatedDocument],
) -> list[CreatedDocument]:
    updates: list[CreatedDocument] = []
    seen_dirs: set[Path] = set()
    for directory in directories:
        if directory in seen_dirs:
            continue
        seen_dirs.add(directory)
        try:
            with os.scandir(directory) as entries:
                for entry in entries:
                    if not entry.name.lower().endswith(".md"):
                        continue
                    try:
                        st = entry.stat()
                    except OSError:
                        continue
                    if not stat.S_ISREG(st.st_mode):
                        continue
                    mtime = datetime.fromtimestamp(st.st_mtime, UTC)
                    if mtime < started:
                        continue
                    prev = existing.get(entry.path)
                    if prev is not None and mtime <= prev.modified:
                        continue
                    updates.append(
                        CreatedDocument(
                            path=entry.path,
                            modified=mtime,
                            title=extract_title(Path(entry.path)),
                            recorded=prev.recorded if prev is not None else False,
                        )
                    )
        except OSError:
            continue
    return updates


def cc_notes_search_path() -> str:
    return os.pathsep.join([os.environ.get("PATH", ""), *map(str, CC_NOTES_INSTALL_DIRS)])


def run_cc_notes(evt: BaseHookEvent, *args: str) -> str | None:
    return evt.ctx.call_cli(["cc-notes", *args], timeout=10, env={"PATH": cc_notes_search_path()}, throw=False)


def is_closed_commitment(fields: Mapping[str, Any]) -> bool:
    return str(fields.get("status") or "").strip().lower() in CLOSED_COMMITMENT_STATUSES


def open_commitment_keys(evt: BaseHookEvent) -> list[str] | None:
    listed = run_cc_notes(evt, "ledger", "list", "--label", f"session:{evt.session_id}", "--json")
    if listed is None:
        return None
    try:
        ledgers = json.loads(listed)
    except json.JSONDecodeError:
        return None
    keys: set[str] = set()
    for ledger in ledgers:
        if (shown := run_cc_notes(evt, "ledger", "show", ledger["id"], "--json")) is None:
            return None
        try:
            rows = json.loads(shown)["rows"]
        except (json.JSONDecodeError, KeyError, TypeError):
            return None
        for row in rows:
            if not is_closed_commitment(row.get("fields") or {}):
                keys.add(row["key"])
    return sorted(keys)


def document_question(doc: CreatedDocument) -> Binary:
    path = Path(doc.path)
    return Binary(
        f'Is the document `{path.parent.name}/{path.name}`, "{doc.title}", about one of the open commitments?'
    )


def pick_documents(evt: BaseHookEvent, docs: Sequence[CreatedDocument]) -> tuple[PickOutcome, list[str], float, int]:
    keys = open_commitment_keys(evt)
    if keys is None:
        return "unreadable", [], 0.0, 0
    if not keys:
        return "no_commitments", [], 0.0, 0
    state = {"open_commitments": keys}
    questions = {f"d{i}": document_question(doc) for i, doc in enumerate(docs)}
    decision = evt.decide(state, questions, timeout=COMPACT_DECIDE_TIMEOUT)
    if decision is None:
        return "no_answer", [], 0.0, 0
    scored: list[tuple[float, datetime, str]] = []
    for i, doc in enumerate(docs):
        match decision.answers.get(f"d{i}"):
            case BinaryAnswer(p_yes=p_yes) if p_yes >= DOCUMENT_PICK_FLOOR:
                scored.append((p_yes, doc.modified, doc.path))
    scored.sort(key=lambda item: (item[0], item[1], item[2]), reverse=True)
    picks = [path for _, _, path in scored[:DOCUMENT_PICK_CAP]]
    outcome: PickOutcome = "picked" if picks else "none"
    return outcome, picks, decision.latency_ms, decision.input_tokens


def render_document_section(pick: DocumentPick, docs: Sequence[CreatedDocument], session_id: str) -> list[str]:
    ordered = sorted(docs, key=lambda doc: (doc.modified, doc.path), reverse=True)
    match pick.outcome:
        case "picked":
            selected = set(pick.picks)
            shown = [doc for doc in ordered if doc.path in selected]
        case "none":
            shown = []
        case _:
            shown = ordered[:FALLBACK_DOCUMENT_CAP]
    total = pick.total
    count = len(shown)
    hint = f"`list_created_documents` (ccx MCP, session {session_id}) or `ccx session docs {session_id}`"
    match pick.outcome:
        case "picked":
            lead = (
                f"Markdown files this session wrote that Jev tied to open commitments ({count} of {total}), "
                f"newest first; reopen any that holds pending work. {hint} lists all {total}."
            )
        case "none":
            lead = (
                f"Jev tied none of the {total} markdown files this session wrote to an open commitment; "
                f"{hint} lists them."
            )
        case "no_answer":
            lead = (
                f"Jev gave no answer, so these are the newest {count} of {total} markdown files this session wrote; "
                f"{hint} lists all {total}."
            )
        case "no_commitments":
            lead = (
                f"This session has no open commitments to judge against, so these are the newest {count} of {total} "
                f"markdown files it wrote; {hint} lists all {total}."
            )
        case "unreadable":
            lead = (
                f"The session's commitments could not be read, so these are the newest {count} of {total} "
                f"markdown files it wrote; {hint} lists all {total}."
            )
        case _:
            return []
    if not shown:
        return [lead]
    groups: dict[Path, list[str]] = {}
    for doc in shown:
        path = Path(doc.path)
        parts = (path.name, local_timestamp(doc.modified).partition("-")[2], doc.title)
        line = "  " + " | ".join(part for part in parts if part)
        groups.setdefault(path.parent, []).append(line)
    return [
        lead,
        *(
            line
            for directory, lines in groups.items()
            for line in (f"{str(directory).rstrip('/')}/", *lines)
        ),
    ]


def deliver_document_pick(evt: BaseHookEvent) -> HookResult | None:
    if evt.is_subagent:
        return None
    claimed: DocumentPick | None = None
    with evt.ctx.s[DocumentPick].mutate(claim=True) as pick:
        if pick.done and not pick.delivered and pick.outcome is not None:
            claimed = pick.model_copy(deep=True)
            pick.delivered = True
    if claimed is None:
        return None
    docs = evt.ctx.s.load(CreatedDocuments).documents
    lines = render_document_section(claimed, docs, evt.session_id)
    return evt.warn(fence(lines)) if lines else None


class NeedsDocumentsBackfill(CustomCondition):
    def check(self, evt: BaseHookEvent) -> bool:
        return not evt.is_subagent and not evt.ctx.s.load(CreatedDocuments).backfilled


class CompactResume(CustomCondition):
    def check(self, evt: BaseHookEvent) -> bool:
        return not evt.is_subagent and isinstance(evt, SessionStartEvent) and evt.source in (
            PI_RESUME_SOURCES if reqenv.provider() == "pi" else RESUME_SOURCES
        )


class PendingDocumentPick(CustomCondition):
    def check(self, evt: BaseHookEvent) -> bool:
        if evt.is_subagent:
            return False
        pick = evt.ctx.s.load(DocumentPick)
        return pick.done and not pick.delivered and pick.outcome is not None


@on(
    Event.PostToolUse,
    only_if=[Tool(*WRITE_TOOLS, *SHELL_TOOLS)],
    skip_if=[FromSubagent()],
    tests={
        Input(tool="Write", file="/tmp/plan.md"): Allow(),
        Input(tool="Edit", file="/tmp/notes.md", state=[CreatedDocuments()]): Allow(),
        Input(tool="MultiEdit", file="/tmp/multi.md", state=[CreatedDocuments()]): Allow(),
        Input(tool="StrReplace", tool_input={"path": "/tmp/replaced.md"}, state=[CreatedDocuments()]): Allow(),
        Input(tool="Bash", command="cat <<'EOF' > /tmp/brief.md\nhello\nEOF", state=[CreatedDocuments()]): Allow(),
        Input(tool="Write", file="/tmp/main.py", state=[CreatedDocuments()]): Allow(),
        Input(tool="Read", file="/tmp/plan.md"): Allow(),
        Input(tool="Write", file="/tmp/sub.md", agent_id="lane-1"): Allow(),
    },
)
def record_documents(evt: PostToolUseEvent) -> HookResult | None:
    if evt.is_subagent:
        return None
    tool_name = evt.tool_name or ""
    targets = md_targets(tool_name, evt.input.raw)
    is_bash = tool_name in SHELL_TOOLS
    if not targets and not is_bash:
        return None
    if targets:
        now = datetime.now(UTC)
        recorded_entries = [entry for path in targets if (entry := read_document(path, recorded=True)) is not None]
        if not recorded_entries and not is_bash:
            return None
        with evt.ctx.s[CreatedDocuments].mutate(claim=True) as state:
            if recorded_entries:
                merge_documents(state, recorded_entries, force=True)
                earliest = min(now, *(entry.modified for entry in recorded_entries))
                state.started = earliest if state.started is None else min(state.started, earliest)
            if is_bash and state.started is not None and state.documents:
                swept = sweep_directories(
                    {Path(doc.path).parent for doc in state.documents},
                    state.started,
                    {doc.path: doc for doc in state.documents},
                )
                merge_documents(state, swept)
        return None
    snapshot = evt.ctx.s.load(CreatedDocuments)
    if not snapshot.documents or snapshot.started is None:
        return None
    swept = sweep_directories(
        {Path(doc.path).parent for doc in snapshot.documents},
        snapshot.started,
        {doc.path: doc for doc in snapshot.documents},
    )
    if not swept:
        return None
    with evt.ctx.s[CreatedDocuments].mutate(claim=True) as state:
        merge_documents(state, swept)
    return None


@on(
    Event.PostToolUse,
    only_if=[NeedsDocumentsBackfill()],
    max_fires=None,
    async_=True,
    tests={
        Input(tool="Read", file="m.py"): Allow(),
        Input(tool="Read", file="m.py", state=[CreatedDocuments(backfilled=True)]): Allow(),
        Input(tool="Read", file="m.py", agent_id="lane-1"): Allow(),
    },
)
def backfill_documents(evt: PostToolUseEvent) -> None:
    if evt.is_subagent:
        return None
    targets: list[Path] = []
    seen: set[str] = set()
    earliest: datetime | None = None
    tool_needle = '"toolCall"' if reqenv.provider() == "pi" else '"tool_use"'
    if (root := next(tree_lines(evt, tool_needle, ".md"), None)) is not None:
        _, session = root
        for event in session.events:
            if not isinstance(event, AssistantEvent) or event.meta.is_sidechain:
                continue
            found = [
                path
                for block in event.blocks
                if isinstance(block, ToolUseBlock)
                for path in md_targets(block.name, block.input)
            ]
            if not found:
                continue
            for path in found:
                key = str(path)
                if key not in seen:
                    targets.append(path)
                    seen.add(key)
            if (ts := event.meta.timestamp) is not None:
                earliest = ts if earliest is None else min(earliest, ts)
    recorded_entries = [entry for path in targets if (entry := read_document(path, recorded=True)) is not None]
    with evt.ctx.s[CreatedDocuments].mutate(claim=True) as state:
        merge_documents(state, recorded_entries)
        if earliest is not None:
            state.started = earliest if state.started is None else min(state.started, earliest)
        if state.started is not None:
            dirs = {*(path.parent for path in targets), *(Path(doc.path).parent for doc in state.documents)}
            if dirs:
                swept = sweep_directories(
                    dirs,
                    state.started,
                    {doc.path: doc for doc in state.documents},
                )
                merge_documents(state, swept)
        state.backfilled = True
    return None


@on(
    Event.PreCompact,
    skip_if=[FromSubagent(), Headless()],
    tests={
        Input(): Allow(),
        Input(
            state=[
                CreatedDocuments(
                    documents=[
                        CreatedDocument(
                            path="/tmp/briefs/auth.md",
                            modified=datetime(2026, 12, 9, 18, 0, tzinfo=UTC),
                            title="Auth plan",
                            recorded=True,
                        )
                    ]
                )
            ]
        ): Allow(),
        Input(agent_id="lane-1"): Allow(),
    },
)
def mark_pending_document_pick(evt: PreCompactEvent) -> None:
    if evt.is_subagent or reqenv.is_headless():
        return None
    docs = evt.ctx.s.load(CreatedDocuments).documents
    if not docs:
        return None
    with evt.ctx.s[DocumentPick].mutate(claim=True) as pick:
        pick.generation += 1
        pick.done = False
        pick.delivered = False
        pick.total = len(docs)
        pick.picks = []
        pick.outcome = None
        pick.latency_ms = 0.0
        pick.input_tokens = 0
    return None


@on(
    Event.PreCompact,
    skip_if=[FromSubagent(), Headless()],
    async_=True,
    tests={
        Input(decide={"error": AssertionError("empty docs reached decide")}): Allow(),
        Input(
            state=[
                CreatedDocuments(
                    documents=[
                        CreatedDocument(
                            path="/tmp/briefs/auth.md",
                            modified=datetime(2026, 12, 9, 18, 0, tzinfo=UTC),
                            title="Auth plan",
                            recorded=True,
                        )
                    ]
                )
            ],
            commands={
                "cc-notes ledger list": json.dumps([{"id": "led1"}]),
                "cc-notes ledger show": json.dumps({"rows": [{"key": "auth", "fields": {"status": "open"}}]}),
            },
            decide={"d0": BinaryAnswer(p_yes=0.95, confidence=0.95)},
        ): Allow(),
        Input(
            state=[
                CreatedDocuments(
                    documents=[
                        CreatedDocument(
                            path="/tmp/briefs/auth.md",
                            modified=datetime(2026, 12, 9, 18, 0, tzinfo=UTC),
                            title="Auth plan",
                            recorded=True,
                        )
                    ]
                )
            ],
            commands={"cc-notes ledger list": "[]"},
            decide={"error": AssertionError("no_commitments reached decide")},
        ): Allow(),
        Input(
            state=[
                CreatedDocuments(
                    documents=[
                        CreatedDocument(
                            path="/tmp/briefs/auth.md",
                            modified=datetime(2026, 12, 9, 18, 0, tzinfo=UTC),
                            title="Auth plan",
                            recorded=True,
                        )
                    ]
                )
            ],
            commands={"cc-notes ledger list": (1, "boom")},
            decide={"error": AssertionError("unreadable reached decide")},
        ): Allow(),
        Input(
            state=[
                CreatedDocuments(
                    documents=[
                        CreatedDocument(
                            path="/tmp/briefs/auth.md",
                            modified=datetime(2026, 12, 9, 18, 0, tzinfo=UTC),
                            title="Auth plan",
                            recorded=True,
                        )
                    ]
                )
            ],
            commands={
                "cc-notes ledger list": json.dumps([{"id": "led1"}]),
                "cc-notes ledger show": json.dumps({"rows": [{"key": "auth", "fields": {"status": "open"}}]}),
            },
            decide={"error": TimeoutError("jev timed out")},
        ): Allow(),
        Input(
            agent_id="lane-1",
            state=[
                CreatedDocuments(
                    documents=[
                        CreatedDocument(
                            path="/tmp/briefs/auth.md",
                            modified=datetime(2026, 12, 9, 18, 0, tzinfo=UTC),
                            title="Auth plan",
                            recorded=True,
                        )
                    ]
                )
            ],
            decide={"error": AssertionError("subagent reached decide")},
        ): Allow(),
    },
)
def select_compact_documents(evt: PreCompactEvent) -> None:
    if evt.is_subagent or reqenv.is_headless():
        return None
    docs = evt.ctx.s.load(CreatedDocuments).documents
    if not docs:
        return None
    gen = evt.ctx.s.load(DocumentPick).generation
    outcome, picks, latency_ms, input_tokens = pick_documents(evt, docs)
    with evt.ctx.s[DocumentPick].mutate(claim=True) as pick:
        if pick.generation > gen:
            return None
        pick.generation = gen
        pick.done = True
        pick.delivered = False
        pick.total = len(docs)
        pick.picks = picks
        pick.outcome = outcome
        pick.latency_ms = latency_ms
        pick.input_tokens = input_tokens
    return None


@on(
    Event.SessionStart,
    only_if=[CompactResume()],
    skip_if=[FromSubagent()],
    tests={
        Input(source="startup"): Allow(),
        Input(source="compact"): Allow(),
        Input(source="compact", state=[DocumentPick(generation=1, done=False, total=1)]): Allow(),
        Input(source="compact", state=[DocumentPick(generation=1, done=True, delivered=True, total=1, outcome="none")]): Allow(),
        Input(
            source="compact",
            session_id="sess-1",
            state=[
                CreatedDocuments(
                    documents=[
                        CreatedDocument(
                            path="/tmp/briefs/auth.md",
                            modified=datetime(2026, 12, 9, 18, 0, tzinfo=UTC),
                            title="Auth plan",
                            recorded=True,
                        )
                    ]
                ),
                DocumentPick(
                    generation=1,
                    done=True,
                    total=1,
                    picks=["/tmp/briefs/auth.md"],
                    outcome="picked",
                ),
            ],
        ): Warn(
            pattern=(
                r"(?s)Markdown files this session wrote that Jev tied to open commitments \(1 of 1\), newest first; "
                r"reopen any that holds pending work\. `list_created_documents` \(ccx MCP, session sess-1\) or "
                r"`ccx session docs sess-1` lists all 1\.\n/tmp/briefs/\n"
                r"  auth\.md \| \d{2}-\d{2} \d{2}:\d{2} \S+ \| Auth plan"
            )
        ),
        Input(
            source="compact",
            session_id="sess-2",
            state=[DocumentPick(generation=1, done=True, total=3, outcome="none")],
        ): Warn(
            pattern=(
                r"Jev tied none of the 3 markdown files this session wrote to an open commitment; "
                r"`list_created_documents` \(ccx MCP, session sess-2\) or `ccx session docs sess-2` lists them\."
            )
        ),
        Input(
            source="resume",
            session_id="sess-r",
            env={"CAPT_HOOK_PROVIDER": "pi"},
            state=[DocumentPick(generation=1, done=True, total=2, outcome="none")],
        ): Warn(pattern=r"ccx session docs sess-r"),
        Input(
            source="fork",
            session_id="sess-f",
            env={"CAPT_HOOK_PROVIDER": "pi"},
            state=[DocumentPick(generation=1, done=True, total=2, outcome="none")],
        ): Warn(pattern=r"ccx session docs sess-f"),
        Input(
            source="reload",
            session_id="sess-l",
            env={"CAPT_HOOK_PROVIDER": "pi"},
            state=[DocumentPick(generation=1, done=True, total=2, outcome="none")],
        ): Warn(pattern=r"ccx session docs sess-l"),
        Input(
            source="resume",
            session_id="sess-c",
            state=[DocumentPick(generation=1, done=True, total=2, outcome="none")],
        ): Allow(),
        Input(
            source="compact",
            agent_id="lane-1",
            state=[DocumentPick(generation=1, done=True, total=1, outcome="none")],
        ): Allow(),
    },
)
def deliver_documents_on_compact(evt: SessionStartEvent) -> HookResult | None:
    return deliver_document_pick(evt)


@on(
    Event.PostToolUse,
    only_if=[PendingDocumentPick()],
    skip_if=[FromSubagent()],
    tests={
        Input(tool="Read", file="/tmp/x.py"): Allow(),
        Input(
            tool="Read",
            file="/tmp/x.py",
            state=[DocumentPick(generation=1, done=True, delivered=True, total=1, outcome="none")],
        ): Allow(),
        Input(
            tool="Read",
            file="/tmp/x.py",
            agent_id="lane-1",
            state=[DocumentPick(generation=1, done=True, total=1, outcome="none")],
        ): Allow(),
        Input(
            tool="Read",
            file="/tmp/x.py",
            session_id="sess-3",
            state=[
                CreatedDocuments(
                    documents=[
                        CreatedDocument(
                            path="/tmp/briefs/auth.md",
                            modified=datetime(2026, 12, 9, 18, 0, tzinfo=UTC),
                            title="Auth plan",
                            recorded=True,
                        )
                    ]
                ),
                DocumentPick(generation=1, done=True, total=1, outcome="no_answer"),
            ],
        ): Warn(
            pattern=(
                r"(?s)Jev gave no answer, so these are the newest 1 of 1 markdown files this session wrote; "
                r"`list_created_documents` \(ccx MCP, session sess-3\) or `ccx session docs sess-3` lists all 1\..*"
                r"auth\.md \| \d{2}-\d{2} \d{2}:\d{2} \S+ \| Auth plan"
            )
        ),
    },
)
def deliver_documents_on_post_tool(evt: PostToolUseEvent) -> HookResult | None:
    return deliver_document_pick(evt)


@on(
    Event.UserPromptSubmit,
    only_if=[PendingDocumentPick()],
    skip_if=[FromSubagent()],
    tests={
        Input(prompt="continue"): Allow(),
        Input(
            prompt="continue",
            state=[DocumentPick(generation=1, done=True, delivered=True, total=1, outcome="none")],
        ): Allow(),
        Input(
            prompt="continue",
            session_id="sess-4",
            state=[
                CreatedDocuments(
                    documents=[
                        CreatedDocument(
                            path="/tmp/briefs/auth.md",
                            modified=datetime(2026, 12, 9, 18, 0, tzinfo=UTC),
                            title="Auth plan",
                            recorded=True,
                        )
                    ]
                ),
                DocumentPick(generation=1, done=True, total=1, outcome="no_commitments"),
            ],
        ): Warn(
            pattern=(
                r"(?s)This session has no open commitments to judge against, so these are the newest 1 of 1 "
                r"markdown files it wrote; `list_created_documents` \(ccx MCP, session sess-4\) or "
                r"`ccx session docs sess-4` lists all 1\..*auth\.md"
            )
        ),
    },
)
def deliver_documents_on_prompt(evt: UserPromptSubmitEvent) -> HookResult | None:
    return deliver_document_pick(evt)
