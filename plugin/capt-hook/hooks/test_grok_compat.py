"""Grok CLI packaging tests: Grok reads ``.grok-plugin/plugin.json`` before ``.claude-plugin/plugin.json``."""

from __future__ import annotations

import json
from pathlib import Path


PLUGIN_ROOT = Path(__file__).resolve().parents[2]
GROK_HANDLER_FIELDS = {"type", "command", "url", "timeout", "env"}


def load(rel: str) -> dict:
    return json.loads((PLUGIN_ROOT / rel).read_text())


def test_grok_manifest_mirrors_claude_manifest_with_grok_hooks() -> None:
    claude = load(".claude-plugin/plugin.json")
    grok = load(".grok-plugin/plugin.json")
    shared = {k: v for k, v in claude.items() if k not in {"version", "dependencies"}}
    assert grok == {**shared, "hooks": "./hooks/grok-hooks.json"}


def test_grok_hooks_carry_only_grok_handler_fields() -> None:
    claude = load("hooks/hooks.json")["hooks"]
    grok = load("hooks/grok-hooks.json")["hooks"]
    assert grok.keys() == claude.keys() == {"SessionStart"}
    for event, groups in grok.items():
        for group, claude_group in zip(groups, claude[event], strict=True):
            for handler, claude_handler in zip(group["hooks"], claude_group["hooks"], strict=True):
                assert handler.keys() <= GROK_HANDLER_FIELDS
                expected = {k: v for k, v in claude_handler.items() if k in GROK_HANDLER_FIELDS}
                expected["command"] = expected["command"].replace("${CLAUDE_PLUGIN_ROOT}", "${GROK_PLUGIN_ROOT}")
                assert handler == expected


def test_claude_session_start_stays_async() -> None:
    (handler,) = load("hooks/hooks.json")["hooks"]["SessionStart"][0]["hooks"]
    assert handler["async"] is True
