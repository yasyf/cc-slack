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
from dataclasses import replace
from datetime import UTC, datetime, timedelta
from pathlib import Path

from captain_hook import Action, CONFIRMED, Event, UNCONFIRMED, app
from captain_hook.conditions import UserSaid
from captain_hook.confirm import CONFIRM_QUESTIONS
from captain_hook.context import VERDICT_TIMEOUT_SECONDS
from captain_hook.events import PreToolUseEvent
from captain_hook.loader import discover_pack
from captain_hook.packs.manager import pack_module_name
from captain_hook.session import SessionStore
from captain_hook.testing.helpers import build_context, mock_event, mock_tool_event
from captain_hook.tickets import Answer, Evidence, UserAnswered, store
from captain_hook.tickets.context import FakeSources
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
        self.assertEqual(len(app._state.hooks), 13)
        for module in ("agent_plane", "common", "drives", "slack_comms_need_proof", "session", "permission", "plain_words", "read_before_reply", "writes"):
            self.assertIn(f"{self.package}.{module}", sys.modules)

        expected = {
            "agent_start": (Event.SubagentStart, False, False),
            "agent_inject": (Event.PreToolUse, False, True),
            "agent_stop": (Event.SubagentStop, False, False),
            "agent_report": (Event.PostToolUse, True, True),
            "session_record": (Event.SessionStart, True, True),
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

    def test_judge_item_trims_agent_tails_and_boilerplate(self) -> None:
        prompt = Evidence(id="words:p1", source="prompt", quote="yea post it", detail="the agent's message it answers ends: " + ("x" * 400))
        asked_here = Evidence(id="operator:C1/1", source="dm-order", quote="what is the status?", detail=self.permission.ASKED_HERE)
        dm_delivered = Evidence(id="operator:D1/2", source="dm-order", quote="post it", detail=self.permission.DM_DELIVERED)
        dm_card = Evidence(id="operator:D1/3", source="dm-order", quote="Yes", detail=f"{self.permission.DM_CARD_PREFIX}Post this in #ops?")
        ledger = Evidence(id="owner:m1", source="owner-ledger", quote="go ahead", detail="the owner's own message, as the communicator's owner ledger holds it")

        self.assertEqual(self.permission.judge_item(prompt), {"source": "prompt", "words": "yea post it"})
        self.assertEqual(self.permission.judge_item(asked_here), {"source": "dm-order", "context": "in this thread", "words": "what is the status?"})
        self.assertEqual(self.permission.judge_item(dm_delivered), {"source": "dm-order", "words": "post it"})
        self.assertEqual(self.permission.judge_item(dm_card), {"source": "dm-order", "context": "Post this in #ops?", "words": "Yes"})
        self.assertEqual(self.permission.judge_item(ledger), {"source": "owner-ledger", "words": "go ahead"})

    def test_judge_item_keeps_whole_detail_for_answers_and_boards(self) -> None:
        ask_detail = "question: Post in #app-followers?\noption (chosen) Post it: details\noption (shown) Hold: don't post"
        ask = Answer(
            id="ask:a1#0",
            source="ask",
            quote="1 and make it short",
            detail=ask_detail,
            question="Post in #app-followers?",
            options={"Post it": "details", "Hold": "don't post"},
            chosen=("Post it",),
            typed="1 and make it short",
        )
        board_detail = (
            "board card: 8. Hand off to Dana\n"
            "Summary line\n"
            "Long markdown draft\n"
            "question: Post the handoff?\n"
            "option (chosen) approved: send it\n"
            "option (shown) rejected: hold it"
        )
        board = Answer(
            id="board:decision:h1",
            source="board",
            quote="approved",
            detail=board_detail,
            question="Post the handoff?",
            options={"approved": "send it", "rejected": "hold it"},
            chosen=("approved",),
        )
        card_detail = "board card: Batch backfill\nEvery post-serving backfill is a bounded batch.\nquestion: Reopen?"
        card = Evidence(id="board:s1:c1", source="board", quote="Yes", detail=card_detail)

        self.assertEqual(self.permission.judge_item(ask), {"source": "ask", "context": ask_detail, "words": "1 and make it short"})
        self.assertEqual(self.permission.judge_item(board), {"source": "board", "context": board_detail, "words": "approved"})
        self.assertEqual(self.permission.judge_item(card), {"source": "board", "context": card_detail, "words": "Yes"})

    def test_destination_of_keeps_thread_opener_and_drops_other_replies(self) -> None:
        evt = PreToolUseEvent(
            _raw={"session_id": "fixture", "tool_name": TOOLS + "slack_reply", "tool_input": THREAD | {"text": "Update ready."}},
            ctx=build_context(),
        )
        write = sys.modules[f"{self.package}.writes"].pending(evt)[0]
        conv = self.permission.Conversation(THREAD["channel_id"], THREAD["thread_ts"])
        ctx = self.permission.context_of(evt, write, conv)
        ctx.facts[self.permission.ChannelRead] = self.permission.ChannelRead({"id": THREAD["channel_id"], "name": "app-followers"})
        ctx.facts[self.permission.Thread] = self.permission.Thread(
            (
                self.permission.Message(THREAD["thread_ts"], "U1", "Dana", "uploads fail"),
                self.permission.Message("1790210200.000001", "U2", "Eli", "same here"),
                self.permission.Message("1790210300.000002", "U3", "Sam", "me too"),
            )
        )
        dest = self.permission.destination_of(ctx)
        self.assertIn("opened by Dana", dest)
        self.assertIn("uploads fail", dest)
        self.assertNotIn("latest replies from others", dest)
        self.assertNotIn("same here", dest)

    def test_judged_items_keep_every_item_but_the_projection_brief_in_collection_order(self) -> None:
        evt = slack_send({"channel_id": "C0CQ9RV3JKV", "text": "Update ready."})
        write = sys.modules[f"{self.package}.writes"].pending(evt)[0]
        conv = self.permission.Conversation("C0CQ9RV3JKV", "")
        base_time = datetime(2026, 12, 9, 12, 0, tzinfo=UTC)
        brief = Evidence(
            id="words:brief",
            source="prompt",
            quote='{"now": "2026-12-09T12:00:00Z", "events": [], "projection": {"lanes": []}}',
            said_at=base_time + timedelta(minutes=99),
        )
        prompts = [
            Evidence(id=f"words:old{i}", source="prompt", quote=f"unrelated prompt {i}", said_at=base_time + timedelta(minutes=i))
            for i in range(30)
        ]
        matched = [
            Evidence(id=f"words:hit{i}", source="prompt", quote=f"post in #sandsql-v2-planning ({i})", said_at=base_time + timedelta(minutes=i))
            for i in range(15)
        ]
        unrelated_board = Answer(
            id="board:decision:other",
            source="board",
            quote="approved",
            detail="board card: Release unrelated tool\nquestion: Ship it?",
            question="Ship it?",
            chosen=("approved",),
        )
        matched_board = Answer(
            id="board:decision:hit",
            source="board",
            quote="approved",
            detail="board card: SandSQL planning update\nquestion: Post in #sandsql-v2-planning?",
            question="Post in #sandsql-v2-planning?",
            chosen=("approved",),
        )
        ctx = replace(
            self.permission.context_of(evt, write, conv),
            sources=FakeSources(said_items=(brief, *prompts, *matched), answer_items=(unrelated_board, matched_board)),
        )
        ctx.facts[self.permission.ChannelRead] = self.permission.ChannelRead({"id": "C0CQ9RV3JKV", "name": "sandsql-v2-planning"})
        rule = self.permission.Judged(over=(UserSaid(), UserAnswered(approved=False)))
        selected = rule.items(ctx)
        selected_ids = [item.id for item in selected]
        expected_ids = [*(f"words:old{i}" for i in range(30)), *(f"words:hit{i}" for i in range(15)), "board:decision:other", "board:decision:hit"]
        self.assertEqual(selected_ids, expected_ids)
        self.assertNotIn("words:brief", selected_ids)

        with mock.patch.object(self.permission, "MAX_EVIDENCE", 20):
            capped_ids = [item.id for item in rule.items(ctx)]
        self.assertEqual(
            capped_ids,
            [*(f"words:old{i}" for i in range(26, 30)), *(f"words:hit{i}" for i in range(15)), "board:decision:hit"],
        )

    def test_judged_verdict_records_state_chars(self) -> None:
        item = Evidence(id="words:a1", source="prompt", quote="post the update")
        evt = slack_send({"channel_id": "C0CQ9RV3JKV", "text": "Update ready."})
        write = sys.modules[f"{self.package}.writes"].pending(evt)[0]
        ctx = self.permission.context_of(evt, write, self.permission.Conversation("C0CQ9RV3JKV", ""))
        ctx.facts[self.permission.ChannelRead] = self.permission.ChannelRead({"id": "C0CQ9RV3JKV", "name": "sandsql-v2-planning"})
        rule = self.permission.Judged(over=())
        expected = len(json.dumps(self.permission.judge_context(ctx, [item]), ensure_ascii=False))
        answer = LabelAnswer("words:a1", {"words:a1": 0.97, "none": 0.03}, 0.9)
        with mock.patch.object(evt.ctx, "decide", return_value=Decision({"permits": answer}, "jev-1.14.0", 100, 90.0)):
            rule.verdict(ctx, [item])
        self.assertEqual(int(ctx.facts[self.permission.JudgeStateChars]), expected)

    def test_proof_judge_sends_only_rule_and_post_text(self) -> None:
        channel_out = json.dumps({"id": THREAD["channel_id"], "name": "acc-dana"})
        root = self.permission.Message(THREAD["thread_ts"], "U0DANA00001", "Dana", "uploads fail")
        for label, handler, rule, text in (
            ("evidence", self.proof.comms_never_asks_for_evidence, self.proof.EVIDENCE_RULE, "Can you send us your logs from this morning?"),
            ("fixed", self.proof.fixed_lines_name_the_proven_user, self.proof.FIXED_RULE, "Dana, this is fixed now."),
        ):
            with self.subTest(label):
                evt = mock_tool_event(
                    TOOLS + "slack_reply",
                    tool_input=THREAD | {"text": text},
                    session_dir=Path(self.tmp.name) / f"proof-{label}",
                )
                with (
                    mock.patch.dict(os.environ, {"CLAUDE_PROJECT_DIR": str(self.permission.FIXTURES / "enabled")}),
                    mock.patch.object(self.proof, "capture", return_value=channel_out),
                    mock.patch.object(self.proof, "thread_root", return_value=root),
                    mock.patch.object(evt, "decide", return_value=Decision(CONFIRMED, "jev-1.14.0", 50, 40.0)) as mocked,
                ):
                    result = handler(evt)
                self.assertEqual(result.action, Action.block)
                state, questions = mocked.call_args.args
                self.assertEqual(state, {"rule": rule, "post": text})
                self.assertEqual(questions, CONFIRM_QUESTIONS)

        evt = mock_tool_event(
            TOOLS + "slack_reply",
            tool_input=THREAD | {"text": "Can you send us your logs from this morning?"},
            session_dir=Path(self.tmp.name) / "proof-failopen",
        )
        with (
            mock.patch.dict(os.environ, {"CLAUDE_PROJECT_DIR": str(self.permission.FIXTURES / "enabled")}),
            mock.patch.object(self.proof, "capture", return_value=channel_out),
            mock.patch.object(self.proof, "thread_root", return_value=root),
            mock.patch.object(evt, "decide", return_value=None),
        ):
            result = self.proof.comms_never_asks_for_evidence(evt)
        self.assertEqual(result.action, Action.warn)
        self.assertIn("allowed", result.message)

        evt_unconfirmed = mock_tool_event(
            TOOLS + "slack_reply",
            tool_input=THREAD | {"text": "Dana, this is fixed now."},
            session_dir=Path(self.tmp.name) / "proof-unconfirmed",
        )
        with (
            mock.patch.dict(os.environ, {"CLAUDE_PROJECT_DIR": str(self.permission.FIXTURES / "enabled")}),
            mock.patch.object(self.proof, "capture", return_value=channel_out),
            mock.patch.object(self.proof, "thread_root", return_value=root),
            mock.patch.object(evt_unconfirmed, "decide", return_value=Decision(UNCONFIRMED, "jev-1.14.0", 50, 40.0)),
        ):
            self.assertIsNone(self.proof.fixed_lines_name_the_proven_user(evt_unconfirmed))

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
            "board": {"ok": {"answers": []}},
            "thread": {"ok": {"messages": [{"ts": THREAD["thread_ts"], "user": "U0DANA00001", "user_name": "Dana", "text": "uploads fail"}]}},
            "thread_seen": {"ok": {"newest": "1790210400.000001", "delivered": False, "after": 2}},
        }
        with mock.patch.object(self.permission, "cc_slack", return_value=parts) as mocked:
            fetched = self.permission.permission_reads(evt, write)
        args = mocked.call_args.args
        self.assertIn("--thread", args)
        self.assertIn("--session", args)
        self.assertIn("sess-1", args)
        self.assertIn("--owner", args)
        self.assertIn("worker-1", args)
        self.assertIn("--since", args)
        self.assertIn("1790210300.000001", args)
        self.writes.remember_reads(evt, fetched)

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
            mock.patch.object(fork_proof, "decide", return_value=Decision(CONFIRMED, "jev-1.14.0", 50, 40.0)),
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


if __name__ == "__main__":
    unittest.main()
