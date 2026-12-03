"""Shared constants and helpers for the cc-context guard pack; registers no hooks."""

from __future__ import annotations

import functools
import json
import os
import re
import shlex
import subprocess
from pathlib import Path
from typing import TYPE_CHECKING

from captain_hook import BaseHookEvent, CommandLine, Deque, DurableState, resolve_binary

if TYPE_CHECKING:
    from collections.abc import Callable

    from captain_hook import Call, Command
    from cc_transcript.command import Occurrence

CCX_SERVERS = frozenset({"cc-context", "plugin_cc-context_cc-context"})

SHELL_TOOLS = ("Bash", "Shell")

EDIT_TOOLS = ("Edit", "Write", "MultiEdit", "NotebookEdit", "StrReplace")

LARGE_READ_BYTES = 20_000

READ_WINDOW_LINES = 100

SNIFF_BYTES = 8_000

GIT_DIFF_SUMMARY_FLAGS = ("--stat", "--numstat", "--shortstat", "--name-only", "--name-status", "--dirstat")

IDENT_ALT = re.compile(r"\b[A-Za-z_]\w*(?:\|[A-Za-z_]\w*)+\b")

LITERAL_SAFE = re.compile(r"^[\w ./:@,=+-]+$")

JSON_FLAG_GLUED = re.compile(r"^(--json(=.*)?|-o=?json|--(output|format)=json)$")
JSON_VALUE_FLAGS = ("-o", "--output", "--format")

STREAMING_FLAGS = frozenset({"-w", "-f", "--watch", "--watch-only", "--follow"})

GH_READS = frozenset(
    {
        ("pr", "view"),
        ("pr", "checks"),
        ("pr", "list"),
        ("pr", "diff"),
        ("pr", "status"),
        ("run", "view"),
        ("run", "list"),
        ("run", "watch"),
        ("issue", "view"),
        ("issue", "list"),
        ("issue", "status"),
    }
)
GH_API_WRITE_FLAGS = ("-X", "--method", "-f", "--raw-field", "-F", "--field", "--input")

SHELL_WORD_EXECUTABLES = frozenset(
    """
    - : ! . [ [[ ]] { } alias autoload bg bind bindkey break builtin bye caller case cd chdir command
    compadd comparguments compcall compctl compdescribe compfiles compgen compgroups complete compopt
    compquote compset comptags comptry compvalues continue coproc declare dirs disable disown do done
    echo echotc echoti elif else emulate enable end esac eval exec exit export false fc fg fi float for
    foreach function functions getln getopts hash help history if in integer jobs kill let limit local
    log logout mapfile nocorrect noglob popd print printf private pushd pushln pwd r read readarray
    readonly rehash repeat return sched select set setopt shift shopt source suspend test then time
    times trap true ttyctl type typeset ulimit umask unalias unfunction unhash unlimit unset unsetopt
    until vared wait whence where which while zcompile zformat zle zmodload zparseopts zregexparse
    zstyle
    """.split()
)

SUBCOMMAND_TOKEN = re.compile(r"^[a-z][a-z0-9-]*$")

MAIN_CONTEXT = "main"

NOTE_SCOPE = "ccx-note"


def context_key(evt: BaseHookEvent) -> str:
    return f"agent:{evt.agent_id}" if evt.is_subagent else MAIN_CONTEXT


def first_sight(evt: BaseHookEvent, note: str) -> str | None:
    return note if evt.ctx.s.once(note, scope=f"{NOTE_SCOPE}:{context_key(evt)}") else None


def once_note(note: str) -> Callable[..., str | None]:
    return lambda evt, *_: first_sight(evt, note)


def rewrote_text(dst: str, gain: str = "same output, token-bounded") -> str:
    return f"Rewrote the command to `{dst}`: {gain}."


def rewrote_note(dst: str, gain: str = "same output, token-bounded") -> Callable[..., str | None]:
    return once_note(rewrote_text(dst, gain))


def call_of(evt: BaseHookEvent, occ: Occurrence) -> Call:
    return next(call for call in evt.cmd.calls() if call.occurrence.index == occ.index)


def output_reaches_terminal(occ: Occurrence) -> bool:
    return not (occ.nesting or occ.piped or occ.command.redirects)


def command_expands(command: Command, markers: tuple[str, ...] = ("$", "`")) -> bool:
    return any(word.value is None or any(marker in word.raw for marker in markers) for word in command.words)


def is_large(path: Path) -> bool:
    return path.is_file() and path.stat().st_size > LARGE_READ_BYTES


def is_text(path: Path) -> bool:
    with path.open("rb") as f:
        return b"\0" not in f.read(SNIFF_BYTES)


def carries_expansion(token: str, *, tilde_only: bool = False) -> bool:
    """Whether ``token`` holds a ``~``/``$`` expansion that a single-quoted rewrite would freeze.

    ``tilde_only`` is for emitters that embed the token in double quotes, where ``$`` still expands.
    """
    return token.startswith("~") or (not tilde_only and "$" in token)


def ccx_bin() -> str | None:
    """Resolve ``ccx`` from ``$CLAUDE_PLUGIN_ROOT/bin``, ``$CURSOR_PLUGIN_ROOT``, the plugin ``bin`` dir, or ``PATH``."""
    extra_dirs: list[Path] = []
    if cursor_root := os.environ.get("CURSOR_PLUGIN_ROOT"):
        root = Path(cursor_root)
        extra_dirs.extend([root / "plugin" / "bin", root / "bin"])
    extra_dirs.append(Path(__file__).resolve().parents[2] / "bin")
    return resolve_binary("ccx", extra_dirs=extra_dirs)


def command_cwd(evt: BaseHookEvent) -> Path | None:
    """Effective working directory for a shell call, honoring Cursor ``Shell``'s ``working_directory``."""
    match evt.input.raw.get("working_directory"):
        case str() as wd if wd:
            path = Path(wd)
            return path if path.is_absolute() or evt.cwd is None else evt.cwd / path
        case _:
            return evt.cwd


def tool_file_path(evt: BaseHookEvent) -> Path | None:
    """Target file path of a file-tool event, supporting both Claude ``file_path`` and Cursor ``path``."""
    if (f := evt.file) is not None:
        return f.path
    match evt.input.raw.get("path"):
        case str() as p if p:
            return Path(p)
        case _:
            return None


@functools.cache
def ccx_supports(*subcmd: str, flag: str | None = None) -> bool:
    """Whether ``ccx <subcmd…> --help`` exits 0 and, when ``flag`` is given, mentions it."""
    ccx = ccx_bin()
    if ccx is None:
        return False
    proc = subprocess.run([ccx, *subcmd, "--help"], capture_output=True, text=True)
    if proc.returncode != 0:
        return False
    return flag is None or flag in proc.stdout + proc.stderr


def gh_read(command: Command) -> bool:
    """Whether ``command`` is a ``gh`` read the GitHub App's read-only token serves.

    The listed verbs only read. ``gh api`` reads unless it names a method or sends a field, either
    of which makes it a write; ``gh api graphql`` always sends its query as a field, so it never
    qualifies, which keeps a mutation off a token that would refuse it.
    """
    match Path(command.executable).name, command.args:
        case "gh", ("api", *rest):
            return not any(arg.startswith(GH_API_WRITE_FLAGS) for arg in rest)
        case "gh", (group, verb, *_):
            return (group, verb) in GH_READS
        case _:
            return False


def app_read(command: Command, ccx: str) -> str | None:
    """``ccx vcs gh -- <args>`` for a ``gh`` read, which then draws on the GitHub App's quota."""
    if not gh_read(command) or not ccx_supports("vcs", "gh"):
        return None
    return f"{shlex.quote(ccx)} vcs gh -- {' '.join(word.raw for word in command.words[1:])}"


def json_flagged(args: tuple[str, ...]) -> bool:
    if any(JSON_FLAG_GLUED.match(a) for a in args):
        return True
    return any(args[i] in JSON_VALUE_FLAGS and args[i + 1] == "json" for i in range(len(args) - 1))


def has_json_output_flag(cl: CommandLine) -> bool:
    return json_flagged(cl.primary.args)


def head_has_json_output_flag(cl: CommandLine) -> bool:
    return cl.head is not None and json_flagged(cl.head.args)


def runs_ccx(command: Command) -> bool:
    return Path(command.unwrapped.executable).name == "ccx"


def is_ccx_command(cl: CommandLine) -> bool:
    return runs_ccx(cl.primary)


def already_wrapped(cl: CommandLine) -> bool:
    return cl.q.any_command(lambda command: runs_ccx(command) and command.unwrapped.args[:1] == ("format",))


def is_single_command(cl: CommandLine) -> bool:
    return len(cl.parts) == 1 and not cl.q.uses_redirect()


def has_streaming_flag(command: Command) -> bool:
    return any(a.split("=", 1)[0] in STREAMING_FLAGS for a in command.args)


def spells_argv(command: Command, text: str, span: tuple[int, int] | None) -> bool:
    """Whether ``span`` of ``text`` holds only ``command``'s own words, separated by whitespace.

    An env prefix, an executable the shell resolves before ``PATH`` (a zsh or bash builtin or
    reserved word, or a function ``text`` defines), or anything the parser folded out of the
    words (a bare substitution, a redirect, a subshell paren) fails the check.
    """
    if (
        span is None
        or command.env
        or command.executable in SHELL_WORD_EXECUTABLES
        or defines_function(text, command.executable)
    ):
        return False
    source = text.encode()
    cursor, end = span
    for word in command.words:
        if word.span is None or source[cursor : word.span[0]].strip():
            return False
        cursor = word.span[1]
    return not source[cursor:end].strip()


def defines_function(text: str, name: str) -> bool:
    """Whether ``text`` defines a shell function ``name``, as ``name()`` or ``function name``.

    The parser keeps a definition's body as commands but drops its name, so the raw text is read.
    """
    word = re.escape(name)
    return re.search(rf"(?:^|[\s;&|(){{}}])(?:function\s+{word}(?=[\s(){{]|$)|{word}\s*\(\s*\))", text) is not None


def is_plain_argv(cl: CommandLine) -> bool:
    return spells_argv(cl.primary, cl.raw, (0, len(cl.raw.encode())))


def command_shape(cl: CommandLine) -> str:
    """The executable, its leading subcommand words, and its sorted flag names, values dropped."""
    cmd = cl.primary
    subcommands: list[str] = []
    for a in cmd.args:
        if a.startswith("-"):
            break
        if SUBCOMMAND_TOKEN.match(a):
            subcommands.append(a)
    flags = sorted(a.split("=", 1)[0] for a in cmd.args if a.startswith("-"))
    return " ".join([cmd.executable, *subcommands, *flags])


def parses_as_json(text: str | bytes) -> bool:
    try:
        json.loads(text)
    except ValueError:
        return False
    return True


def looks_like_json(s: object) -> bool:
    """Whether ``s`` is text holding one JSON document or NDJSON lines, by a real parse."""
    if not isinstance(s, (str, bytes)) or not (trimmed := s.strip()):
        return False
    if parses_as_json(trimmed):
        return True
    lines = [ln for ln in trimmed.splitlines() if ln.strip()]
    return len(lines) >= 2 and all(parses_as_json(ln) for ln in lines)


class JsonShapes(DurableState, scope="global"):
    """Command shapes observed emitting JSON, oldest first."""

    shapes: Deque[256]


def load_shapes(evt: BaseHookEvent) -> set[str]:
    return set(JsonShapes.load(evt).shapes)


def record_shape(evt: BaseHookEvent, shape: str) -> None:
    with JsonShapes.mutate(evt) as s:
        if shape in s.shapes:
            s.shapes.remove(shape)
        s.shapes.append(shape)
