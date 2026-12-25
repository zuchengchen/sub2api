"""Offline controls for the read-only runner prerequisite, no privilege needed."""
from contextlib import redirect_stdout
from io import StringIO
import os
from pathlib import Path
import runpy
from types import SimpleNamespace
import unittest
from unittest.mock import Mock, patch

P = runpy.run_path(Path(__file__).with_name("preflight.py"))
status = P["packet_filter_status"]
check = P["check_isolation_prerequisite"]


def receipt(raw, code=0):
    return SimpleNamespace(returncode=code, stdout=raw, stderr=b"private")


class FilterPrerequisiteTests(unittest.TestCase):
    def test_complete_status(self):
        self.assertEqual(status(receipt(
            b"Status: Enabled for 1 day 00:11:22         Debug: Urgent\n"
            b"Hostid: 0x0\nState Table\n")), "Enabled")
        self.assertEqual(status(receipt(
            b"Status: Disabled for 0 days 00:00:00      Debug: Urgent\n"
            b"Counters\n  Enabled 10\n")), "Disabled")
        self.assertEqual(status(receipt(b"Status: Disabled                       Debug: Urgent\n")),
                         "Disabled")

    def test_indeterminate(self):
        for sample in (b"", b"\n", b"Status: Enabled", b"note: Status: Enabled\n",
                       b"Status: Enabled\nStatus: Disabled\n", b"Status: Enabled\\n\n",
                       b"Status: Enabled unexpectedly\n", b"Status: Unknown\n",
                       b"Status: Enabled for 0 days 00:00:\n"):
            with self.subTest(sample=sample), self.assertRaises(RuntimeError):
                status(receipt(sample))
        with self.assertRaises(RuntimeError):
            status(receipt(b"Status: Enabled\n", 1))

    def test_only_read_status_on_public_ci(self):
        for state in ("Disabled", "Enabled"):
            data = receipt(("Status: " + state + "\nprivate\n").encode())
            out = StringIO()
            with patch.dict(os.environ, FIXTURE_VISIBILITY="public"), patch.dict(
                    check.__globals__, require_ci=lambda: None), patch.dict(
                    check.__globals__, run=Mock(return_value=data)), redirect_stdout(out):
                if state == "Disabled":
                    with self.assertRaisesRegex(RuntimeError, "global PF"):
                        check()
                else:
                    check()
                check.__globals__["run"].assert_called_once_with(
                    "packet filter status", "/usr/bin/sudo", "-n", "--", "/sbin/pfctl",
                    "-s", "info", env={"PATH": "/usr/bin:/bin:/usr/sbin:/sbin", "LC_ALL": "C"})
            self.assertIn("pf=" + state + " capture=not_started", out.getvalue())
            self.assertNotIn("private", out.getvalue())

    def test_refuses_other_environments_before_privilege(self):
        with patch.dict(os.environ, {}, clear=True), patch.dict(
                check.__globals__, run=Mock()) as env:
            with self.assertRaises(RuntimeError):
                check()
            with patch.dict(env, require_ci=lambda: None):
                with self.assertRaisesRegex(RuntimeError, "public repository"):
                    check()
            env["run"].assert_not_called()
