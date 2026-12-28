# /// script
# dependencies = ["capt-hook>=12.122.10"]
# ///

from __future__ import annotations

import json
import os
import sqlite3
import sys
import tempfile
import unittest
from unittest import mock
from contextlib import closing
from copy import copy
from datetime import UTC, datetime, timedelta
from pathlib import Path

from captain_hook import Action, Event, app
from captain_hook.context import VERDICT_TIMEOUT_SECONDS
from captain_hook.events import PreToolUseEvent
from captain_hook.loader import discover_pack
from captain_hook.packs.manager import pack_module_name
from captain_hook.session import SessionStore
from captain_hook.testing.helpers import build_context, mock_event, mock_tool_event
from captain_hook.tickets import Evidence, store
from captain_hook.tickets.decide import JEV_UNSETTLED, FailedOpen, Verdict
from spawnllm import DecideError, Decision, LabelAnswer, Refused

HOOKS = Path(__file__).resolve().parents[1]
PLUGIN_ROOT = Path(__file__).resolve().parents[3]
TOOLS = "mcp__plugin_cc-slack_cc-slack__"
THREAD = {"channel_id": "C0APPTHREAD", "thread_ts": "1790210144.444179"}


def slack_send(tool_input: dict[str, object]) -> PreToolUseEvent:
    return PreToolUseEvent(_raw={"session_id": "fixture", "tool_name": TOOLS + "slack_send", "tool_input": tool_input}, ctx=build_context())

class PackTest(unittest.TestCase):
    @classmethod
    def setUpClass(cls) -> None:
        app.reset()
        name = PLUGIN_ROOT.name
        discover_pack(name, HOOKS)
        cls.package = f"captain_hook._packs.{pack_module_name(name)}"
        cls.common = sys.modules[f"{cls.package}.common"]
        cls.agent_plane = sys.modules[f"{cls.package}.agent_plane"]
        cls.session = sys.modules[f"{cls.package}.session"]
        cls.permission = sys.modules[f"{cls.package}.permission"]
        cls.permission_request = sys.modules[f"{cls.package}.permission_request"]
        cls.proof = sys.modules[f"{cls.package}.slack_comms_need_proof"]
        cls.read_guard = sys.modules[f"{cls.package}.read_before_reply"]
        cls.writes = sys.modules[f"{cls.package}.writes"]
        cls.original_bin = cls.common.BIN

    @classmethod
    def tearDownClass(cls) -> None:
        cls.common.BIN = cls.original_bin
        app.reset()

    def setUp(self) -> None:
        self.tmp = tempfile.TemporaryDirectory()
        self.home = Path(self.tmp.name) / "home"
        self.home.mkdir()
        self.saved_home = os.environ.get("DAEMONKIT_HOME")
        os.environ["DAEMONKIT_HOME"] = str(self.home)

    def tearDown(self) -> None:
        self.common.BIN = self.original_bin
        if self.saved_home is None:
            os.environ.pop("DAEMONKIT_HOME", None)
        else:
            os.environ["DAEMONKIT_HOME"] = self.saved_home
        self.tmp.cleanup()

    def plane(
        self,
        *,
        scope: str = "cc-slack",
        pending_for: str | None = None,
        subjects: tuple[tuple[str, str | None, str], ...] = (),
        directives: tuple[tuple[str, str, int | None], ...] = (),
    ) -> None:
        db = self.home / ".local" / "state" / "cc-slack" / "cc-interact-v1" / "state.db"
        db.parent.mkdir(parents=True)
        rows = subjects or (("s1", None, scope),)
        pending = directives or ((("s1", pending_for, None),) if pending_for is not None else ())
        with closing(sqlite3.connect(db)) as conn, conn:
            conn.execute("CREATE TABLE subjects (id TEXT PRIMARY KEY, session_id TEXT, scope TEXT)")
            conn.execute("CREATE TABLE directives (subject_id TEXT, agent_id TEXT, delivered_at INTEGER)")
            conn.executemany("INSERT INTO subjects VALUES (?, ?, ?)", rows)
            conn.executemany("INSERT INTO directives VALUES (?, ?, ?)", pending)

    def stub(
        self,
        *,
        stdout: str = "",
        stdout_bytes: bytes | None = None,
        stderr: str = "",
        returncode: int = 0,
    ) -> Path:
        root = Path(self.tmp.name)
        record = root / "call.json"
        binary = root / "stub"
        output = stdout.encode() if stdout_bytes is None else stdout_bytes
        binary.write_text(
            "#!/usr/bin/env python3\n"
            "import json, pathlib, sys\n"
            f"pathlib.Path({str(record)!r}).write_text(json.dumps({{'argv': sys.argv[1:], 'stdin': sys.stdin.read()}}))\n"
            f"sys.stdout.buffer.write({output!r})\n"
            f"sys.stderr.write({stderr!r})\n"
            f"raise SystemExit({returncode})\n"
        )
        binary.chmod(0o755)
        self.common.BIN = binary
        return record

    def test_discover_pack_loads_every_module_and_hook(self) -> None:
        self.assertEqual(app._state.load_errors, [])
        self.assertEqual(len(app._state.hooks), 17)
        for module in ("agent_plane", "common", "drives", "slack_comms_need_proof", "session", "permission", "permission_request", "plain_words", "read_before_reply", "writes"):
            self.assertIn(f"{self.package}.{module}", sys.modules)

        expected = {
            "agent_start": (Event.SubagentStart, False, False),
            "agent_inject": (Event.PreToolUse, False, True),
            "agent_stop": (Event.SubagentStop, False, False),
            "agent_report": (Event.PostToolUse, True, True),
            "session_record": (Event.SessionStart, True, True),
            "session_start": (Event.SessionStart, False, True),
            "pre_compact": (Event.PreCompact, False, True),
            "channel_check": (Event.Stop, False, True),
            "pi_permission_request": (Event.PermissionRequest, False, True),
            "slack_writes_need_permission": (Event.PreToolUse, False, True),
            "slack_posts_use_plain_words": (Event.PreToolUse, False, True),
            "comms_never_asks_for_evidence": (Event.PreToolUse, False, True),
            "fixed_lines_name_the_proven_user": (Event.PreToolUse, False, True),
            "replies_read_their_thread_first": (Event.PreToolUse, False, True),
            "thread_reads_are_recorded": (Event.PostToolUse, False, True),
            "own_replies_are_recorded": (Event.PostToolUse, False, True),
            "pickups_are_recorded": (Event.PostToolUse, False, True),
        }
        actual = {
            hook.name: (hook.spec.events, hook.spec.async_, hook.spec.skip_planning_agents)
            for hook in app._state.hooks
        }
        self.assertEqual(actual, expected)

    def test_agent_inject_emits_verbatim_context_without_approval(self) -> None:
        text = (
            "Directives from the demo steering channel (operator-authorized):\n"
            "- [operator #17] inspect the exact payload\n"
            "Act on each directive once, then continue your task."
        )
        envelope = json.dumps(
            {"hookSpecificOutput": {"hookEventName": "PreToolUse", "additionalContext": text}}
        )
        evt = mock_event(Event.PreToolUse, tool="Bash", command="go test ./...")
        self.stub(stdout=envelope + "\n")
        result = self.agent_plane.agent_inject(evt)
        self.assertEqual(result.action, Action.warn)
        self.assertEqual(result.message, text)
        self.assertFalse(result.approve)

    def test_call_bin_execs_the_artifact_binrun_recorded(self) -> None:
        cases = (
            ("fresh", True, "", "artifact"),
            ("stale", False, "", "launcher"),
            ("pinned-runner", True, "/opt/dev/binrun", "launcher"),
            ("unspawnable", True, "", "launcher"),
        )
        for label, fresh, runner, expected in cases:
            with self.subTest(label):
                artifact = self.stub(stdout="artifact").with_name("stub")
                if label == "unspawnable":
                    artifact.write_text("#!/nonexistent/interpreter\n")
                plugin = Path(self.tmp.name) / label / "plugin"
                (plugin / "bin").mkdir(parents=True)
                launcher = plugin / "bin" / "cc-slack"
                launcher.write_text("#!/bin/sh\necho launcher\n")
                launcher.chmod(0o755)
                descriptor = plugin / "bin" / "cc-slack.binrun"
                descriptor.write_text("{}")
                name = str(descriptor).replace("%", "%25").replace("/", "%2F")
                record = self.home / ".daemonkit" / "binrun" / "resolved" / name
                record.parent.mkdir(parents=True, exist_ok=True)
                record.write_text(f"{artifact}\n")
                stamp = descriptor.stat().st_mtime + (60 if fresh else -60)
                os.utime(record, (stamp, stamp))
                self.common.BIN = launcher
                os.environ["BINRUN_BIN"] = runner
                self.addCleanup(os.environ.pop, "BINRUN_BIN", None)
                evt = mock_event(Event.PreToolUse, tool="Bash", command="go test ./...")
                self.assertEqual((self.common.call_bin(evt, "agent-inject") or "").strip(), expected)

    def test_agent_inject_rejects_invalid_envelopes(self) -> None:
        evt = mock_event(Event.PreToolUse, tool="Bash", command="go test ./...")
        for label, envelope in (
            (
                "wrong-event",
                {"hookSpecificOutput": {"hookEventName": "PostToolUse", "additionalContext": "text"}},
            ),
            ("missing-event", {"hookSpecificOutput": {"additionalContext": "text"}}),
            (
                "empty-context",
                {"hookSpecificOutput": {"hookEventName": "PreToolUse", "additionalContext": ""}},
            ),
        ):
            with self.subTest(case=label):
                self.stub(stdout=json.dumps(envelope))
                self.assertIsNone(self.agent_plane.agent_inject(evt))

    def test_agent_stop_translates_block_decision(self) -> None:
        evt = mock_event(Event.SubagentStop, agent_type="Explore", agent_id="a1")
        self.stub(stdout='{"decision":"block","reason":"finish the requested check"}\n')
        result = self.agent_plane.agent_stop(evt)
        self.assertEqual(result.action, Action.block)
        self.assertEqual(result.message, "finish the requested check")

    def test_parsing_hooks_fail_open(self) -> None:
        inject_evt = mock_event(Event.PreToolUse, tool="Bash", command="ls")
        stop_evt = mock_event(Event.SubagentStop, agent_type="worker", agent_id="a1")
        for label, stdout, returncode in (
            ("garbage", "not-json", 0),
            ("non-zero", "", 1),
            ("empty", "", 0),
        ):
            with self.subTest(hook="agent-inject", case=label):
                self.stub(stdout=stdout, returncode=returncode)
                self.assertIsNone(self.agent_plane.agent_inject(inject_evt))
            with self.subTest(hook="agent-stop", case=label):
                self.stub(stdout=stdout, returncode=returncode)
                self.assertIsNone(self.agent_plane.agent_stop(stop_evt))

    def test_side_effect_hooks_forward_raw_payload_and_return_none(self) -> None:
        cases = (
            (self.agent_plane.agent_start, "agent-start", mock_event(Event.SubagentStart, agent_id="a1")),
            (self.agent_plane.agent_report, "agent-report", mock_event(Event.PostToolUse, tool="Task", prompt="inspect")),
            (self.session.session_record, "session-record", mock_event(Event.SessionStart, source="startup")),
        )
        for hook, subcommand, evt in cases:
            with self.subTest(subcommand=subcommand):
                evt._raw["contract_marker"] = subcommand
                record = self.stub(stdout="ignored output")
                self.assertIsNone(hook(evt))
                call = json.loads(record.read_text())
                self.assertEqual(call["argv"], [subcommand])
                self.assertEqual(json.loads(call["stdin"]), evt._raw)

    def test_invalid_utf8_output_fails_open_for_every_binary_hook(self) -> None:
        cases = (
            (self.agent_plane.agent_start, mock_event(Event.SubagentStart, agent_id="a1")),
            (self.agent_plane.agent_inject, mock_event(Event.PreToolUse, tool="Bash", command="ls")),
            (self.agent_plane.agent_stop, mock_event(Event.SubagentStop, agent_type="worker", agent_id="a1")),
            (self.agent_plane.agent_report, mock_event(Event.PostToolUse, tool="Task", prompt="inspect")),
            (self.session.session_record, mock_event(Event.SessionStart, source="startup")),
        )
        for hook, evt in cases:
            with self.subTest(hook=hook.__name__):
                self.stub(stdout_bytes=b"\xff")
                self.assertIsNone(hook(evt))

    def test_agent_inject_skips_the_binary_without_a_pending_directive(self) -> None:
        self.plane(pending_for="someone-else")
        record = self.stub(stdout="unused")
        evt = mock_event(Event.PreToolUse, tool="Bash", command="ls")
        evt._raw["agent_id"] = "a1"
        self.assertIsNone(self.agent_plane.agent_inject(evt))
        self.assertFalse(record.exists())

    def test_agent_inject_calls_the_binary_for_a_pending_directive(self) -> None:
        self.plane(pending_for="a1")
        record = self.stub(stdout="")
        evt = mock_event(Event.PreToolUse, tool="Bash", command="ls")
        evt._raw["agent_id"] = "a1"
        self.assertIsNone(self.agent_plane.agent_inject(evt))
        self.assertEqual(json.loads(record.read_text())["argv"], ["agent-inject"])

    def test_pending_directive_counts_only_the_cc_slack_scope(self) -> None:
        self.plane(scope="/some/repo", pending_for="a1")
        record = self.stub(stdout="unused")
        evt = mock_event(Event.PreToolUse, tool="Bash", command="ls")
        evt._raw["agent_id"] = "a1"
        self.assertIsNone(self.agent_plane.agent_inject(evt))
        self.assertFalse(record.exists())

    def test_agent_inject_skips_pending_directive_on_another_session(self) -> None:
        self.plane(
            subjects=(("s-other", "sess-other", "cc-slack"), ("s-mine", "sess-mine", "cc-slack")),
            directives=(("s-other", "", None), ("s-mine", "", 1700000000)),
        )
        record = self.stub(stdout="unused")
        evt = mock_event(Event.PreToolUse, tool="Bash", command="ls")
        evt._raw["session_id"] = "sess-mine"
        self.assertIsNone(self.agent_plane.agent_inject(evt))
        self.assertFalse(record.exists())

    def test_agent_inject_calls_the_binary_for_a_pending_directive_on_this_session(self) -> None:
        self.plane(
            subjects=(("s-other", "sess-other", "cc-slack"), ("s-mine", "sess-mine", "cc-slack")),
            directives=(("s-mine", "", None),),
        )
        record = self.stub(stdout="")
        evt = mock_event(Event.PreToolUse, tool="Bash", command="ls")
        evt._raw["session_id"] = "sess-mine"
        self.assertIsNone(self.agent_plane.agent_inject(evt))
        self.assertEqual(json.loads(record.read_text())["argv"], ["agent-inject"])

    def test_agent_inject_uses_broad_query_when_session_has_no_subject(self) -> None:
        self.plane(
            subjects=(("s-other", "sess-other", "cc-slack"),),
            directives=(("s-other", "", None),),
        )
        record = self.stub(stdout="")
        evt = mock_event(Event.PreToolUse, tool="Bash", command="ls")
        evt._raw["session_id"] = "sess-new"
        self.assertIsNone(self.agent_plane.agent_inject(evt))
        self.assertEqual(json.loads(record.read_text())["argv"], ["agent-inject"])

    def test_stop_and_report_skip_the_binary_without_a_subject(self) -> None:
        self.plane(scope="/some/repo")
        record = self.stub(stdout='{"decision":"block","reason":"unused"}')
        self.assertIsNone(self.agent_plane.agent_stop(mock_event(Event.SubagentStop, agent_type="w", agent_id="a1")))
        self.assertIsNone(self.agent_plane.agent_report(mock_event(Event.PostToolUse, tool="Task", prompt="x")))
        self.assertFalse(record.exists())

    def test_a_downed_daemon_skips_the_binary(self) -> None:
        (self.home / ".daemonkit" / "a" / "com.yasyf.cc-slack").mkdir(parents=True)
        record = self.stub(stdout="unused")
        self.assertIsNone(self.session.session_record(mock_event(Event.SessionStart, source="startup")))
        self.assertFalse(record.exists())

    def read(self, session: Path, tool: str = TOOLS + "slack_thread", agent_id: str | None = None, **result: object) -> None:
        output = json.dumps({"channel_id": THREAD["channel_id"], "thread_ts": THREAD["thread_ts"], "messages": [], **result})
        self.read_guard.thread_reads_are_recorded(mock_tool_event(tool, event=Event.PostToolUse, tool_input=THREAD, output=output, agent_id=agent_id, session_dir=session))

    def refused(self, session: Path, agent_id: str | None = None) -> bool:
        evt = mock_tool_event(TOOLS + "slack_reply", tool_input=THREAD | {"text": "On it."}, agent_id=agent_id, session_dir=session)
        result = self.read_guard.replies_read_their_thread_first(evt)
        return result is not None and result.action == Action.block

    def test_a_reply_without_a_read_is_refused_and_names_the_read(self) -> None:
        evt = mock_tool_event(TOOLS + "slack_reply", tool_input=THREAD | {"text": "On it."}, session_dir=Path(self.tmp.name) / "session")
        result = self.read_guard.replies_read_their_thread_first(evt)
        self.assertEqual(result.action, Action.block)
        self.assertIn(f"`slack_thread` with `channel_id` {THREAD['channel_id']} and `thread_ts` {THREAD['thread_ts']}", result.message)
        self.assertNotIn("1000", result.message)

    def test_a_reply_after_a_full_read_is_allowed(self) -> None:
        session = Path(self.tmp.name) / "session"
        self.read(session)
        self.assertFalse(self.refused(session))

    def test_a_read_older_than_ten_minutes_is_refused(self) -> None:
        session = Path(self.tmp.name) / "session"
        self.read(session)
        slot = SessionStore(session)[self.read_guard.ThreadReads]
        reads = slot.get()
        reads.reads = {key: read.model_copy(update={"at": datetime.now(UTC) - timedelta(minutes=10, seconds=1)}) for key, read in reads.reads.items()}
        slot.set(reads)
        self.assertTrue(self.refused(session))

    def test_a_truncated_read_is_not_a_full_read(self) -> None:
        session = Path(self.tmp.name) / "truncated"
        self.read(session, truncated=True)
        self.assertTrue(self.refused(session))

    def test_a_read_of_only_what_is_new_counts_unless_it_is_cut(self) -> None:
        since = THREAD | {"since_ts": "1790210300.000001"}
        whole = Path(self.tmp.name) / "whole"
        self.read_guard.thread_reads_are_recorded(mock_tool_event(TOOLS + "slack_thread", event=Event.PostToolUse, tool_input=since, output=json.dumps(since | {"messages": []}), session_dir=whole))
        self.assertFalse(self.refused(whole))
        cut = Path(self.tmp.name) / "cut"
        self.read_guard.thread_reads_are_recorded(mock_tool_event(TOOLS + "slack_thread", event=Event.PostToolUse, tool_input=since, output=json.dumps(since | {"messages": [], "truncated": True}), session_dir=cut))
        self.assertTrue(self.refused(cut))

    def test_a_reply_records_its_ts_for_the_agent_that_posted_it(self) -> None:
        session = Path(self.tmp.name) / "session"
        posted = json.dumps(THREAD | {"ts": "1790210350.000001", "posted": True})
        self.read_guard.own_replies_are_recorded(mock_tool_event(TOOLS + "slack_reply", event=Event.PostToolUse, tool_input=THREAD | {"text": "On it."}, output=posted, agent_id="a1", session_dir=session))
        self.read_guard.own_replies_are_recorded(mock_tool_event(TOOLS + "slack_reply", event=Event.PostToolUse, tool_input=THREAD | {"text": "On it."}, output='{"ticket_id":"t1"}', session_dir=session))
        self.assertEqual(list(SessionStore(session)[self.read_guard.ThreadReads].get().posted), [f"a1/{THREAD['channel_id']}/1790210350.000001"])

    def test_a_truncated_read_keeps_the_whole_read_before_it(self) -> None:
        session = Path(self.tmp.name) / "session"
        self.read(session, messages=[{"ts": "1790210300.000001"}])
        self.read(session, truncated=True, messages=[{"ts": "1790210400.000001"}])
        read = SessionStore(session)[self.read_guard.ThreadReads].get().reads[f"main/{THREAD['thread_ts']}"]
        self.assertEqual((read.through, read.gap), ("1790210300.000001", "truncated"))
        self.assertFalse(self.refused(session))

    def test_a_read_printed_as_lines_records_the_last_ts_it_reached(self) -> None:
        lines = f"thread {THREAD['thread_ts']} in {THREAD['channel_id']}\n2026-09-24 10:00  1790210300.000001  Ada [from_user]    on it\n  2026-09-24 10:01  1790210999.000001 quoted\n"
        whole = Path(self.tmp.name) / "whole"
        self.read_guard.thread_reads_are_recorded(mock_tool_event(TOOLS + "slack_thread", event=Event.PostToolUse, tool_input=THREAD, output=lines, session_dir=whole))
        read = SessionStore(whole)[self.read_guard.ThreadReads].get().reads[f"main/{THREAD['thread_ts']}"]
        self.assertEqual((read.through, read.gap), ("1790210300.000001", ""))
        self.assertFalse(self.refused(whole))
        cut = Path(self.tmp.name) / "cut"
        truncated = lines + "truncated: the thread holds more messages than these\n"
        self.read_guard.thread_reads_are_recorded(mock_tool_event(TOOLS + "slack_thread", event=Event.PostToolUse, tool_input=THREAD, output=truncated, session_dir=cut))
        self.assertTrue(self.refused(cut))

    def test_a_read_clears_only_the_agent_that_read(self) -> None:
        session = Path(self.tmp.name) / "session"
        self.read(session, agent_id="a1")
        self.assertTrue(self.refused(session))
        self.assertFalse(self.refused(session, agent_id="a1"))

    def test_the_cli_read_counts(self) -> None:
        cli = Path(self.tmp.name) / "cli"
        command = f"cc-slack thread --channel {THREAD['channel_id']} --thread {THREAD['thread_ts']} --since-ts 1790210300.000001"
        self.read_guard.thread_reads_are_recorded(mock_tool_event(event=Event.PostToolUse, command=command, output=json.dumps({"messages": []}), session_dir=cli))
        self.assertFalse(self.refused(cli))

    def test_a_session_a_drive_binds_is_a_drive_session(self) -> None:
        drives = sys.modules[f"{self.package}.drives"]
        state = Path(self.tmp.name) / "long-running"
        (state / "legacy").mkdir(parents=True)
        (state / "legacy" / "drive.json").write_text(json.dumps({"driver": {"session": "s-legacy"}}))
        (state / "current").mkdir()
        with closing(sqlite3.connect(state / "current" / "drive.db")) as db:
            db.execute("CREATE TABLE rows (collection TEXT, key TEXT, body TEXT)")
            db.executemany(
                "INSERT INTO rows VALUES (?, ?, ?)",
                [
                    ("", "roles", json.dumps({"communicator": {"session": "s-root"}})),
                    ("", "subcoordinators", json.dumps({"Platform": {"session": "s-sub"}})),
                    ("", "communicators", json.dumps({"Priority o1": {"session": "s-seat"}})),
                    ("", "slack", json.dumps({"channels": {"": {"id": "C0DRIVE0001"}, "Platform": {"id": "C0DRIVE0002"}}})),
                    ("handlers", "h1", json.dumps({"session": "s-handler"})),
                    ("handlers", "h2", json.dumps({"session": None})),
                ],
            )
            db.commit()
        (state / "broken").mkdir()
        (state / "broken" / "drive.json").write_text("not json")
        (state / "stray.txt").write_text("")
        with mock.patch.dict(os.environ, {"LONG_RUNNING_STATE": str(state)}):
            self.assertEqual(
                [drives.bound_to_drive(session) for session in ("s-legacy", "s-root", "s-sub", "s-seat", "s-handler", "s-other", "")],
                [True, True, True, True, True, False, False],
            )
        reply = THREAD | {"text": "On it."}
        home = {"CLAUDE_LONG_RUNNING_DRIVE": "current", "LONG_RUNNING_STATE": str(state)}
        with mock.patch.dict(os.environ, home), mock.patch.object(drives, "his_dm", return_value={"D0HISDM0001"}):
            self.assertEqual(
                [drives.drive_home(mock_tool_event(TOOLS + tool, tool_input=write)) for tool, write in (("slack_reply", reply | {"channel_id": "C0DRIVE0002"}), ("slack_edit", reply | {"channel_id": "D0HISDM0001", "ts": "1790210144.444180"}), ("slack_reply", reply), ("slack_thread", reply | {"channel_id": "C0DRIVE0001"}))],
                [True, True, False, False],
            )
        with mock.patch.dict(os.environ, {"LONG_RUNNING_STATE": str(state)}), mock.patch.object(drives, "his_dm", return_value={"D0HISDM0001"}):
            self.assertFalse(drives.drive_home(mock_tool_event(TOOLS + "slack_reply", tool_input=reply | {"channel_id": "C0DRIVE0002"})))

    def test_cursor_mcp_tool_names_and_shell_tool_are_recognized(self) -> None:
        writes = sys.modules[f"{self.package}.writes"]
        for name, expected_verb in (
            ("MCP:slack_send", "post"),
            ("MCP:cc-slack:slack_reply", "post"),
            ("mcp__cc-slack__slack_edit", "edit"),
            ("MCP:slack_delete", "delete"),
            ("MCP:slack_channel_invite", "invite"),
        ):
            with self.subTest(tool=name):
                evt = mock_tool_event(name, tool_input=THREAD | {"text": "On it."})
                found = writes.pending(evt)
                self.assertEqual(len(found), 1)
                self.assertEqual(found[0].verb, expected_verb)

        shell_evt = mock_tool_event("Shell", tool_input={"command": f"cc-slack reply --channel {THREAD['channel_id']} --thread {THREAD['thread_ts']} --text 'On it.'"})
        found = writes.pending(shell_evt)
        self.assertEqual(len(found), 1)
        self.assertEqual(found[0].verb, "post")
        self.assertEqual(found[0].thread, THREAD["thread_ts"])

        thread_evt = mock_tool_event("MCP:cc-slack:slack_thread", tool_input=THREAD)
        self.assertEqual(writes.read_threads(thread_evt), [THREAD["thread_ts"]])

    def test_redacted_cloud_agent_post_tool_use_records_thread_read(self) -> None:
        session = Path(self.tmp.name) / "cloud-session"
        read_evt = mock_tool_event(
            "MCP:cc-slack:slack_thread",
            event=Event.PostToolUse,
            tool_input=THREAD | {"since_ts": "1790210300.000001"},
            output='{"redacted": true}',
            session_dir=session,
        )
        self.read_guard.thread_reads_are_recorded(read_evt)
        reply_evt = mock_tool_event("MCP:slack_reply", tool_input=THREAD | {"text": "On it."}, session_dir=session)
        self.assertIsNone(self.read_guard.replies_read_their_thread_first(reply_evt))

        # Non-redacted error output without messages must still NOT record a read.
        err_session = Path(self.tmp.name) / "err-session"
        err_evt = mock_tool_event(
            "MCP:slack_thread",
            event=Event.PostToolUse,
            tool_input=THREAD,
            output='{"error": "rate_limited"}',
            session_dir=err_session,
        )
        self.read_guard.thread_reads_are_recorded(err_evt)
        self.assertTrue(self.refused(err_session))

    def test_cursor_config_enables_permissions_when_cursor_project_dir_set(self) -> None:
        writes = sys.modules[f"{self.package}.writes"]
        proj = Path(self.tmp.name) / "cursor-proj"
        (proj / ".cursor").mkdir(parents=True)
        (proj / ".cursor" / "cc-slack.toml").write_text("[permissions]\nenabled = true\nproof_channels = ['outage*']\n")
        with mock.patch.dict(os.environ, {"CURSOR_PROJECT_DIR": str(proj), "CLAUDE_PROJECT_DIR": ""}):
            perms = writes.permissions()
            self.assertTrue(perms.enabled)
            self.assertEqual(perms.proof_channels, ("outage*",))

    def test_judge_allows_when_sure_refuses_when_sure_and_fails_open_otherwise(self) -> None:
        item = Evidence(id="words:a1", source="prompt", quote="post the update")
        evt = slack_send({"channel_id": "C0CQ9RV3JKV", "text": "Update ready."})
        write = sys.modules[f"{self.package}.writes"].pending(evt)[0]
        ctx = self.permission.context_of(evt, write, self.permission.Conversation("C0CQ9RV3JKV", ""))
        ctx.facts[self.permission.ChannelRead] = self.permission.ChannelRead({"id": "C0CQ9RV3JKV", "name": "sandsql-v2-planning"})
        rule = self.permission.Judged(over=())

        def judged(answer: LabelAnswer | Refused) -> Verdict:
            with mock.patch.object(evt.ctx, "decide", return_value=Decision({"permits": answer}, "jev-1.14.0", 100, 90.0)):
                return rule.verdict(ctx, [item])

        for label, answer, pick in (
            ("allow", LabelAnswer("words:a1", {"words:a1": 0.97, "none": 0.03}, 0.9), "words:a1"),
            ("split-allow", LabelAnswer("ccn:a1", {"ccn:a1": 0.72, "ccn:a2": 0.21, "none": 0.07}, 0.65), "ccn:a1"),
            ("permit-mass-over-two-items", LabelAnswer("words:a1", {"words:a1": 0.55, "words:a2": 0.35, "none": 0.10}, 0.2), "words:a1"),
        ):
            with self.subTest(label):
                verdict = judged(answer)
                self.assertEqual((verdict.allow, verdict.relied_on), (True, [pick]))
        with self.subTest("sure-none"):
            verdict = judged(LabelAnswer("none", {"none": 0.95, "words:a1": 0.05}, 0.9))
            self.assertEqual((verdict.allow, verdict.explained), (False, JEV_UNSETTLED))
        for label, answer in (("unsure-none-mass", LabelAnswer("words:a1", {"words:a1": 0.75, "none": 0.25}, 0.5)), ("refused", Refused())):
            with self.subTest(label), self.assertRaisesRegex(FailedOpen, "jev-1.14.0 was not sure"):
                judged(answer)

    def test_judge_context_builds_named_fields_and_permits_question(self) -> None:
        evt = slack_send({"channel_id": "C0CQ9RV3JKV", "text": "Update ready.", "no_watch": True})
        write = sys.modules[f"{self.package}.writes"].pending(evt)[0]
        conv = self.permission.Conversation("C0CQ9RV3JKV", "")
        ctx = self.permission.context_of(evt, write, conv)
        ctx.facts[self.permission.ChannelRead] = self.permission.ChannelRead({"id": "C0CQ9RV3JKV", "name": "sandsql-v2-planning"})
        said_at = datetime(2026, 12, 9, 17, 15, tzinfo=UTC)
        items = [
            Evidence(id="words:a1", source="prompt", quote="post the update", said_at=said_at),
            Evidence(id="ccn:b2", source="ccn", quote="always allow tests", detail="Allow test posts?"),
        ]
        state = self.permission.judge_context(ctx, items)
        self.assertEqual(set(state), {"rules", "write", "evidence"})
        self.assertEqual(
            state["write"],
            {"destination": "#sandsql-v2-planning (C0CQ9RV3JKV)", "verb": "post", "channel": "C0CQ9RV3JKV", "text": "Update ready."},
        )
        self.assertEqual(
            state["evidence"],
            {
                "words:a1": {"source": "prompt", "said_at": store.stamp(said_at), "words": "post the update"},
                "ccn:b2": {"source": "ccn", "context": "Allow test posts?", "words": "always allow tests"},
            },
        )
        question = self.permission.permits_question(items)
        self.assertEqual(list(question.options), ["none", "words:a1", "ccn:b2"])

    def test_decide_calls_jev_and_fails_open_on_timeout_or_error(self) -> None:
        item = Evidence(id="words:a1", source="prompt", quote="post the update")
        evt = slack_send({"channel_id": "C0CQ9RV3JKV", "text": "Update ready."})
        write = sys.modules[f"{self.package}.writes"].pending(evt)[0]
        conv = self.permission.Conversation("C0CQ9RV3JKV", "")
        ctx = self.permission.context_of(evt, write, conv)
        ctx.facts[self.permission.ChannelRead] = self.permission.ChannelRead({"id": "C0CQ9RV3JKV", "name": "sandsql-v2-planning"})
        rule = self.permission.Judged(over=())
        for exc in (TimeoutError("no jev decision within 5s"), DecideError(503, "unavailable")):
            with self.subTest(type(exc).__name__):
                with mock.patch.object(evt.ctx, "decide", side_effect=exc) as mocked, mock.patch.object(self.permission, "record_decide_failure"):
                    with self.assertRaises(type(exc)):
                        rule.verdict(ctx, [item])
                    _, kwargs = mocked.call_args
                    self.assertEqual(kwargs["provider"], self.permission.JEV_MODEL)
                    self.assertEqual(kwargs["timeout"], VERDICT_TIMEOUT_SECONDS)
                self.assertIsInstance(exc, self.permission.CHECK_FAILURES)

    def test_permission_reads_shared_with_read_guard_and_proof_hooks(self) -> None:
        session_dir = Path(self.tmp.name) / "shared-batch"
        evt = mock_tool_event(
            TOOLS + "slack_reply",
            tool_input=THREAD | {"text": "Can you send us your logs?"},
            session_dir=session_dir,
            agent_id="worker-1",
        )
        evt._raw["session_id"] = "sess-1"
        stale = self.read_guard.ThreadReads(
            reads={
                f"worker-1/{THREAD['thread_ts']}": self.read_guard.ThreadRead(
                    at=datetime.now(UTC) - timedelta(minutes=15),
                    through="1790210300.000001",
                )
            }
        )
        evt.ctx.state[self.read_guard.ThreadReads].set(stale)
        write = self.writes.pending(evt)[0]
        parts = {
            "dm_peer": {"ok": {"peer": "", "peer_name": ""}},
            "channel_info": {"ok": {"id": THREAD["channel_id"], "name": "acc-dana"}},
            "grants": {"ok": {"answers": []}},
            "answers": {"ok": {"answers": []}},
            "ranked_answers": {"ok": {"answers": []}},
            "board": {"ok": {"answers": []}},
            "thread": {"ok": {"messages": [{"ts": THREAD["thread_ts"], "user": "U0DANA00001", "user_name": "Dana", "text": "uploads fail"}]}},
            "thread_seen": {"ok": {"newest": "1790210400.000001", "delivered": False, "after": 2}},
        }
        with mock.patch.object(self.permission, "cc_slack", return_value=parts) as mocked:
            fetched = self.permission.permission_reads(evt, write)
        args = mocked.call_args.args
        self.assertIn("--query", args)
        self.assertIn("Can you send us your logs?", args)
        self.assertIn("--thread", args)
        self.assertIn("--session", args)
        self.assertIn("sess-1", args)
        self.assertIn("--owner", args)
        self.assertIn("worker-1", args)
        self.assertIn("--since", args)
        self.assertIn("1790210300.000001", args)
        self.writes.remember_reads(evt, fetched)

        join_evt = mock_tool_event(TOOLS + "slack_channel_join", tool_input={"channel_id": THREAD["channel_id"]})
        join_write = self.writes.pending(join_evt)[0]
        with mock.patch.object(self.permission, "cc_slack", return_value=parts) as mocked_join:
            self.permission.permission_reads(join_evt, join_write)
        self.assertNotIn("--query", mocked_join.call_args.args)

        fork_read = copy(evt)
        with mock.patch.object(self.read_guard, "capture", side_effect=AssertionError("must use batched thread_seen")):
            blocked = self.read_guard.replies_read_their_thread_first(fork_read)
        self.assertEqual(blocked.action, Action.block)
        self.assertIn("2 messages behind", blocked.message)

        fork_proof = copy(evt)
        with (
            mock.patch.dict(os.environ, {"CLAUDE_PROJECT_DIR": str(self.permission.FIXTURES / "enabled")}),
            mock.patch.object(self.proof, "capture", side_effect=AssertionError("must use batched channel_info")),
            mock.patch.object(self.proof, "read_thread", side_effect=AssertionError("must use batched thread")),
        ):
            proof_block = self.proof.comms_never_asks_for_evidence(fork_proof)
        self.assertEqual(proof_block.action, Action.block)

        errored = self.writes.PermissionReads(
            THREAD["channel_id"],
            fetched.tag,
            parts | {"thread_seen": {"error": "db locked"}, "thread": {"error": "thread_not_found"}},
            thread=THREAD["thread_ts"],
            since="1790210300.000001",
        )
        self.writes.remember_reads(evt, errored)
        with mock.patch.object(self.read_guard, "capture", side_effect=AssertionError("must not refetch errored thread_seen")):
            self.assertIsNone(self.read_guard.replies_read_their_thread_first(copy(evt)))
        with (
            mock.patch.dict(os.environ, {"CLAUDE_PROJECT_DIR": str(self.permission.FIXTURES / "enabled")}),
            mock.patch.object(self.proof, "capture", side_effect=AssertionError("must not refetch channel_info")),
            mock.patch.object(self.proof, "read_thread", side_effect=AssertionError("must not refetch errored thread")),
        ):
            self.assertIsNone(self.proof.thread_root(copy(evt), write))

        dm_evt = mock_tool_event(TOOLS + "slack_send", tool_input={"channel_id": "D0DANA0001", "text": "Can you send your logs?"})
        dm_reads = self.writes.PermissionReads("D0DANA0001", "", {"dm_peer": {"ok": {"peer": "U0DANA00001"}}})
        self.writes.remember_reads(dm_evt, dm_reads)
        with (
            mock.patch.dict(os.environ, {"CLAUDE_PROJECT_DIR": str(self.permission.FIXTURES / "enabled")}),
            mock.patch.object(self.proof, "capture", side_effect=AssertionError("must skip channel-info for DM")),
        ):
            self.assertIsNone(self.proof.comms_never_asks_for_evidence(copy(dm_evt)))

    def test_recorded_words_uses_ranked_answers_and_enforces_revocation_below_bound(self) -> None:
        dm_evt = slack_send(self.permission.DM_ROLLOUT)
        dm_write = self.writes.pending(dm_evt)[0]
        dm_conv = self.permission.Conversation(self.permission.OWNER_DM, "", self.permission.OWNER_USER, "Wren", ("Wren",), own=True, own_dm=self.permission.OWNER_DM)
        dm_reads = self.writes.PermissionReads(
            self.permission.OWNER_DM,
            "",
            {
                "dm_peer": self.permission.DM_PEER_PART,
                "grants": {"ok": {"answers": []}},
                "answers": {"ok": {"answers": self.permission.DM_ALL}},
                "ranked_answers": {"ok": {"answers": self.permission.DM_TOP}},
                "board": {"ok": {"answers": []}},
            },
        )
        dm_ctx = self.permission.context_of(dm_evt, dm_write, dm_conv, reads=dm_reads)
        with mock.patch.object(self.permission, "daemon_answers", side_effect=AssertionError("must use batched ranked_answers")):
            dm_items = self.permission.RecordedWords().evidence(dm_ctx)
        self.assertEqual(
            [item.id for item in dm_items or ()],
            [self.permission.ruling_evidence(answer).id for answer in self.permission.DM_TOP],
        )

        revoked_dm_reads = self.writes.PermissionReads(
            self.permission.OWNER_DM,
            "",
            {
                "dm_peer": self.permission.DM_PEER_PART,
                "grants": {"ok": {"answers": [self.permission.DM_REVOKED]}},
                "answers": {"ok": {"answers": [*self.permission.DM_ALL, self.permission.DM_REVOKED]}},
                "ranked_answers": {"ok": {"answers": self.permission.DM_TOP}},
                "board": {"ok": {"answers": []}},
            },
        )
        revoked_dm_ctx = self.permission.context_of(dm_evt, dm_write, dm_conv, reads=revoked_dm_reads)
        self.assertIsNone(self.permission.RecordedWords().evidence(revoked_dm_ctx))

        ch_evt = slack_send(self.permission.LANDED)
        ch_write = self.writes.pending(ch_evt)[0]
        ch_conv = self.permission.Conversation(self.permission.FOLLOWERS, "")
        ch_reads = self.writes.PermissionReads(
            self.permission.FOLLOWERS,
            "",
            {
                "dm_peer": {"ok": {"peer": "", "peer_name": ""}},
                "channel_info": {"ok": {"id": self.permission.FOLLOWERS, "name": "app-followers"}},
                "grants": {"ok": {"answers": []}},
                "answers": {"ok": {"answers": self.permission.CHANNEL_ALL}},
                "ranked_answers": {"ok": {"answers": self.permission.CHANNEL_TOP}},
                "board": {"ok": {"answers": []}},
            },
        )
        ch_ctx = self.permission.context_of(ch_evt, ch_write, ch_conv, reads=ch_reads)
        with mock.patch.object(self.permission, "daemon_answers", side_effect=AssertionError("must use batched ranked_answers")):
            ch_items = self.permission.RecordedWords().evidence(ch_ctx)
        self.assertEqual(
            [item.id for item in ch_items or ()],
            [self.permission.ruling_evidence(answer).id for answer in self.permission.CHANNEL_TOP],
        )

        revoked_ch_reads = self.writes.PermissionReads(
            self.permission.FOLLOWERS,
            "",
            {
                "dm_peer": {"ok": {"peer": "", "peer_name": ""}},
                "channel_info": {"ok": {"id": self.permission.FOLLOWERS, "name": "app-followers"}},
                "grants": {"ok": {"answers": [self.permission.REVOKED]}},
                "answers": {"ok": {"answers": [*self.permission.CHANNEL_ALL, self.permission.REVOKED]}},
                "ranked_answers": {"ok": {"answers": self.permission.CHANNEL_TOP}},
                "board": {"ok": {"answers": []}},
            },
        )
        revoked_ch_ctx = self.permission.context_of(ch_evt, ch_write, ch_conv, reads=revoked_ch_reads)
        self.assertIsNone(self.permission.RecordedWords().evidence(revoked_ch_ctx))

    def test_pi_session_lifecycle_hooks_fire_and_skip_claude(self) -> None:
        text = "You are watching #app-followers."
        envelope = json.dumps({"hookSpecificOutput": {"hookEventName": "SessionStart", "additionalContext": text}})
        record = self.stub(stdout=envelope + "\n")

        for provider in ("claude", "cursor"):
            with mock.patch.dict(os.environ, {"CAPT_HOOK_PROVIDER": provider}):
                self.assertIsNone(self.session.session_start(mock_event(Event.SessionStart)))
                self.assertIsNone(self.session.pre_compact(mock_event(Event.PreCompact)))
                self.assertIsNone(self.session.channel_check(mock_event(Event.Stop)))
                self.assertFalse(record.exists())

        with mock.patch.dict(os.environ, {"CAPT_HOOK_PROVIDER": "pi"}):
            res = self.session.session_start(mock_event(Event.SessionStart))
            self.assertIsNotNone(res)
            self.assertEqual(res.action, Action.warn)
            self.assertEqual(res.message, text)
            self.assertEqual(json.loads(record.read_text())["argv"], ["session-start"])

            record.unlink()
            self.assertIsNone(self.session.pre_compact(mock_event(Event.PreCompact)))
            self.assertEqual(json.loads(record.read_text())["argv"], ["pre-compact"])

            record.unlink()
            self.assertIsNone(self.session.channel_check(mock_event(Event.Stop)))
            self.assertEqual(json.loads(record.read_text())["argv"], ["channel-check"])

    def test_pi_root_transcript_resolved_from_header_and_registry(self) -> None:
        root_dir = Path(self.tmp.name) / "pi"
        root_dir.mkdir()
        root_file = root_dir / "2026-12-27_root-sid.jsonl"
        root_lines = [
            json.dumps({"type": "session", "version": 3, "id": "root-sid", "timestamp": "2026-12-27T00:00:00Z", "cwd": str(root_dir)}),
            json.dumps({"type": "message", "id": "m1", "timestamp": "2026-12-27T00:00:01Z", "message": {"role": "user", "content": [{"type": "text", "text": f"reply to {self.permission.DANA_URL}"}]}}),
        ]
        root_file.write_text("\n".join(root_lines) + "\n")

        child_file = root_dir / "2026-12-27_child-sid.jsonl"
        child_lines = [
            json.dumps({"type": "session", "version": 3, "id": "child-sid", "parentSession": str(root_file), "timestamp": "2026-12-27T00:00:02Z", "cwd": str(root_dir)}),
            json.dumps({"type": "message", "id": "m2", "timestamp": "2026-12-27T00:00:03Z", "message": {"role": "user", "content": [{"type": "text", "text": "status?"}]}}),
        ]
        child_file.write_text("\n".join(child_lines) + "\n")

        evt = PreToolUseEvent(
            _raw={"session_id": "child-sid", "agent_id": "lane-1", "transcript_path": str(child_file), "tool_name": TOOLS + "slack_send", "tool_input": self.permission.DANA},
            ctx=build_context(),
        )
        with mock.patch.dict(os.environ, {"CAPT_HOOK_PROVIDER": "pi"}):
            resolved_evt, root_id = self.permission.with_root_transcript(evt)
        self.assertEqual(root_id, "root-sid")
        self.assertEqual(resolved_evt.ctx.root_path, root_file)
        self.assertIsNotNone(resolved_evt.ctx.root_transcript)
        self.assertIn(self.permission.DANA_URL, resolved_evt.ctx.root_transcript.first_prompt or "")

        sessions_dir = Path(self.tmp.name) / "sessions"
        sessions_dir.mkdir()
        (sessions_dir / "root-sid.json").write_text(
            json.dumps({"v": 1, "id": "root-sid", "harness": "pi", "pid": os.getpid(), "cwd": str(root_dir), "session_file": str(root_file), "started_at": "2026-12-27T00:00:00Z"})
        )
        child_no_parent = root_dir / "2026-12-27_child2.jsonl"
        child_no_parent.write_text(json.dumps({"type": "session", "version": 3, "id": "child-2", "timestamp": "2026-12-27T00:00:02Z", "cwd": str(root_dir)}) + "\n")
        evt_reg = PreToolUseEvent(
            _raw={"session_id": "child-2", "agent_id": "lane-2", "transcript_path": str(child_no_parent), "tool_name": TOOLS + "slack_send", "tool_input": self.permission.DANA},
            ctx=build_context(),
        )
        with mock.patch.dict(os.environ, {"CAPT_HOOK_PROVIDER": "pi", "AGENT_CORE_SESSIONS_DIR": str(sessions_dir), "PI_PARENT_SESSION_ID": "root-sid"}):
            resolved_reg, reg_root_id = self.permission.with_root_transcript(evt_reg)
        self.assertEqual(reg_root_id, "root-sid")
        self.assertEqual(resolved_reg.ctx.root_path, root_file)
        self.assertIsNotNone(resolved_reg.ctx.root_transcript)

    def test_pi_channel_orders_and_card_taps_match_agent_core_source(self) -> None:
        order_payload = json.dumps({"channel_id": self.permission.OWNER_DM, "ts": "1791950000.000100", "text": "go ahead", "operator": True})
        order_line = f'<channel source="cc-slack" type="slack.message">\n{order_payload}\n</channel>'
        self.assertIsNotNone(self.permission.ORDER_LINE.fullmatch(order_line))

        tap_payload = json.dumps({"action_ts": "1791950000.000900", "label": "Yes", "question": self.permission.DANA_CARD, "options": ["Yes", "No"]})
        tap_line = f'<channel source="cc-slack" type="slack.action">\n{tap_payload}\n</channel>'
        self.assertIsNotNone(self.permission.CARD_TAP_LINE.fullmatch(tap_line))

    def test_pi_permission_request_routes_decisions_and_skips_non_pi(self) -> None:
        evt = mock_event(Event.PermissionRequest, tool="Bash", command="rm -rf build")
        record = self.stub(stdout=json.dumps({"action": "allow"}) + "\n")

        for provider in ("claude", "cursor"):
            with mock.patch.dict(os.environ, {"CAPT_HOOK_PROVIDER": provider}):
                self.assertIsNone(self.permission_request.pi_permission_request(evt))
                self.assertFalse(record.exists())

        with mock.patch.dict(os.environ, {"CAPT_HOOK_PROVIDER": "pi"}):
            res = self.permission_request.pi_permission_request(evt)
            self.assertIsNotNone(res)
            self.assertEqual(res.action, Action.allow)
            called = json.loads(record.read_text())
            self.assertEqual(called["argv"], ["permission-request"])
            self.assertEqual(json.loads(called["stdin"])["tool_name"], "Bash")

            self.stub(stdout=json.dumps({"action": "block", "reason": "Denied by operator in Slack: use rg"}) + "\n")
            res = self.permission_request.pi_permission_request(evt)
            self.assertIsNotNone(res)
            self.assertEqual(res.action, Action.block)
            self.assertEqual(res.message, "Denied by operator in Slack: use rg")

            self.stub(stdout=json.dumps({"action": "block"}) + "\n")
            res = self.permission_request.pi_permission_request(evt)
            self.assertIsNotNone(res)
            self.assertEqual(res.action, Action.block)
            self.assertEqual(res.message, "Denied by operator in Slack")

            self.stub(stdout=json.dumps({"action": "rewrite", "updated_input": {"command": "ls"}}) + "\n")
            res = self.permission_request.pi_permission_request(evt)
            self.assertIsNotNone(res)
            self.assertEqual(res.action, Action.rewrite)
            self.assertEqual(res.updated_input, {"command": "ls"})

            for fallback_out in (json.dumps({"action": "fallthrough"}) + "\n", "", "not-json"):
                self.stub(stdout=fallback_out)
                self.assertIsNone(self.permission_request.pi_permission_request(evt))

    def test_malformed_daemon_writes_without_channel_id_block_before_lookup(self) -> None:
        parts = {
            "dm_peer": {"error": "dm-peer needs channel_id (or a Slack url)"},
            "grants": {"ok": {"answers": []}},
            "answers": {"ok": {"answers": []}},
            "ranked_answers": {"ok": {"answers": []}},
            "rooms": {"ok": {"announced_in": []}},
        }
        for tool, extra in (("slack_send", {}), ("slack_reply", {"thread_ts": THREAD["thread_ts"]})):
            with self.subTest(tool):
                evt = mock_tool_event(TOOLS + tool, tool_input={"channel": "D0DANA0001", "text": "hello"} | extra)
                evt._raw |= {"session_id": "fixture", "tool_use_id": "toolu_fixture"}
                with (
                    mock.patch.object(self.permission, "cc_slack", return_value=parts) as read,
                    mock.patch.object(self.permission, "drive_session", return_value=False),
                    mock.patch.object(self.permission, "unchecked", wraps=self.permission.unchecked) as unchecked_call,
                    mock.patch.object(self.permission, "named_ticket", wraps=self.permission.named_ticket) as named,
                    mock.patch.object(self.permission, "kept_ticket") as kept,
                ):
                    result = self.permission.slack_writes_need_permission(evt)
                self.assertEqual(result.action, Action.block)
                self.assertEqual(result.message, self.permission.UNADDRESSED)
                self.assertIsNone(result.system_message)
                self.assertLessEqual(len(result.message.encode("utf-8")), 120)
                read.assert_not_called()
                unchecked_call.assert_not_called()
                named.assert_not_called()
                kept.assert_not_called()


if __name__ == "__main__":
    unittest.main()
