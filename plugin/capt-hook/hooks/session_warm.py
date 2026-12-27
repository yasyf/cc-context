"""Pre-warm the ``ccx`` binary cache at pi session start, mirroring ``hooks.json``."""

from __future__ import annotations

from captain_hook import Allow, Event, Harness, Input, SessionStartEvent, on

from .common import ccx_bin


@on(
    Event.SessionStart,
    only_if=[Harness("pi")],
    async_=True,
    tests={
        Input(source="startup"): Allow(),
        Input(source="startup", env={"CAPT_HOOK_PROVIDER": "pi"}): Allow(),
    },
)
def warm_ccx_binary(evt: SessionStartEvent) -> None:
    if ccx := ccx_bin():
        evt.ctx.call_cli([ccx, "--version"], timeout=10, throw=False)
    return None
