from __future__ import annotations

import json

from captain_hook import BaseHookEvent, Event, HookResult, on
from captain_hook.util import reqenv

from . import common


@on(Event.SessionStart, async_=True)
def session_record(evt: BaseHookEvent) -> None:
    common.call_bin(evt, "session-record")


@on(Event.SessionStart)
def session_start(evt: BaseHookEvent) -> HookResult | None:
    if reqenv.provider() != "pi":
        return None
    out = common.call_bin(evt, "session-start", timeout=15)
    if not out:
        return None
    try:
        envelope = json.loads(out)
    except (json.JSONDecodeError, TypeError):
        return None
    if not isinstance(envelope, dict):
        return None
    specific = envelope.get("hookSpecificOutput")
    if isinstance(specific, dict) and specific.get("hookEventName") == "SessionStart":
        text = specific.get("additionalContext")
        if isinstance(text, str) and text:
            return evt.context(text)
    return None


@on(Event.PreCompact)
def pre_compact(evt: BaseHookEvent) -> None:
    if reqenv.provider() != "pi":
        return None
    common.call_bin(evt, "pre-compact", timeout=15)
    return None


@on(Event.Stop)
def channel_check(evt: BaseHookEvent) -> None:
    if reqenv.provider() != "pi":
        return None
    common.call_bin(evt, "channel-check", timeout=15)
    return None
