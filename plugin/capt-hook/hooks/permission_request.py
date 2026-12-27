from __future__ import annotations

import json
import math

from captain_hook import Event, HookResult, PermissionRequestEvent, on
from captain_hook.util import reqenv

from . import common

DEFAULT_TIMEOUT = 290
DEADLINE_MARGIN = 5
MIN_TIMEOUT = 1


@on(Event.PermissionRequest)
def pi_permission_request(evt: PermissionRequestEvent) -> HookResult | None:
    if reqenv.provider() != "pi":
        return None
    left = reqenv.seconds_left()
    timeout = DEFAULT_TIMEOUT if left is None else max(MIN_TIMEOUT, math.floor(left - DEADLINE_MARGIN))
    payload = dict(evt._raw)
    payload["timeout_seconds"] = timeout
    out = common.call_bin(evt, "permission-request", timeout=timeout + DEADLINE_MARGIN, payload=payload)
    if not out:
        return None
    try:
        decision = json.loads(out)
    except (json.JSONDecodeError, TypeError):
        return None
    if not isinstance(decision, dict):
        return None
    action = decision.get("action")
    if action == "allow":
        return evt.allow()
    if action == "block":
        reason = decision.get("reason")
        return evt.block(reason if isinstance(reason, str) and reason else "Denied by operator in Slack")
    if action == "rewrite" and isinstance(updated := decision.get("updated_input"), dict):
        return evt.rewrite(updated)
    return None
