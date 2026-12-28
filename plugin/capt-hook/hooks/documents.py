"""Record markdown documents written by a session and summarize their count on compaction resume."""

from __future__ import annotations

import os
import stat
from collections.abc import Iterable, Mapping, Sequence
from datetime import UTC, datetime
from pathlib import Path
from typing import Any

from captain_hook import (
    Allow,
    BaseHookEvent,
    CustomCondition,
    Event,
    FromSubagent,
    HookResult,
    Input,
    PostToolUseEvent,
    SessionStartEvent,
    Tool,
    Warn,
    on,
    session_state,
    tree_lines,
)
from captain_hook.util import reqenv
from cc_transcript.command import parse_command_line
from cc_transcript.models import AssistantEvent, ToolUseBlock
from pydantic import BaseModel, Field

from .common import SHELL_TOOLS

WRITE_TOOLS = ("Write", "Edit", "MultiEdit", "StrReplace")
RESUME_SOURCES = frozenset({"compact"})
PI_RESUME_SOURCES = RESUME_SOURCES | {"resume", "fork", "reload"}
TITLE_CAP = 80
YAML_BLOCK_SCALARS = frozenset({"|", ">", "|-", ">-", "|+", ">+"})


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


def flat_clip(text: str, cap: int) -> str:
    flat = " ".join(text.split())
    return flat if len(flat) <= cap else flat[: cap - 1] + "…"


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


def format_documents_summary(count: int, session_id: str) -> str:
    noun = "markdown document" if count == 1 else "markdown documents"
    return f"{count} {noun} written this session: `ccx session docs {session_id}` or `list_created_documents`."


class NeedsDocumentsBackfill(CustomCondition):
    def check(self, evt: BaseHookEvent) -> bool:
        return not evt.is_subagent and not evt.ctx.s.load(CreatedDocuments).backfilled


class CompactResume(CustomCondition):
    def check(self, evt: BaseHookEvent) -> bool:
        return not evt.is_subagent and isinstance(evt, SessionStartEvent) and evt.source in (
            PI_RESUME_SOURCES if reqenv.provider() == "pi" else RESUME_SOURCES
        )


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
    Event.SessionStart,
    only_if=[CompactResume()],
    skip_if=[FromSubagent()],
    tests={
        Input(source="startup"): Allow(),
        Input(source="compact"): Allow(),
        Input(source="compact", state=[CreatedDocuments()]): Allow(),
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
                )
            ],
        ): Warn(
            pattern=r"1 markdown document written this session: `ccx session docs sess-1` or `list_created_documents`\."
        ),
        Input(
            source="compact",
            session_id="sess-2",
            state=[
                CreatedDocuments(
                    documents=[
                        CreatedDocument(
                            path="/tmp/briefs/auth.md",
                            modified=datetime(2026, 12, 9, 18, 0, tzinfo=UTC),
                            title="Auth plan",
                            recorded=True,
                        ),
                        CreatedDocument(
                            path="/tmp/briefs/rollout.md",
                            modified=datetime(2026, 12, 9, 18, 5, tzinfo=UTC),
                            title="Rollout",
                            recorded=True,
                        ),
                    ]
                )
            ],
        ): Warn(
            pattern=r"2 markdown documents written this session: `ccx session docs sess-2` or `list_created_documents`\."
        ),
        Input(
            source="resume",
            session_id="sess-r",
            env={"CAPT_HOOK_PROVIDER": "pi"},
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
        ): Warn(pattern=r"ccx session docs sess-r"),
        Input(
            source="fork",
            session_id="sess-f",
            env={"CAPT_HOOK_PROVIDER": "pi"},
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
        ): Warn(pattern=r"ccx session docs sess-f"),
        Input(
            source="reload",
            session_id="sess-l",
            env={"CAPT_HOOK_PROVIDER": "pi"},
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
        ): Warn(pattern=r"ccx session docs sess-l"),
        Input(
            source="resume",
            session_id="sess-c",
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
        ): Allow(),
        Input(
            source="compact",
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
        ): Allow(),
    },
)
def deliver_documents_on_compact(evt: SessionStartEvent) -> HookResult | None:
    if evt.is_subagent:
        return None
    if not (count := len(evt.ctx.s.load(CreatedDocuments).documents)):
        return None
    return evt.warn(format_documents_summary(count, evt.session_id))
