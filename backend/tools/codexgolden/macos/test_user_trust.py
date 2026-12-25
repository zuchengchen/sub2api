"""Exercise temporary trust cleanup without executing macOS commands."""
from pathlib import Path
import runpy
from types import SimpleNamespace
import unittest
from unittest.mock import Mock, patch

P = runpy.run_path(Path(__file__).with_name("user_trust.py"))


def receipt(raw, code=0):
    return SimpleNamespace(returncode=code, stdout=raw, stderr=b"private")


class UserTrustTests(unittest.TestCase):
    teardown = ["remove user trust", "restore keychains", "delete temporary keychain",
                "restored keychains", "cleanup explicit anchor check", "cleanup negative control"]
    original = b'"/mock/first keychain"\n"/mock/second"\n'

    def exercise(self, *, fail=(), replies=None, paths=None, body_error=None):
        trust = P["user_trust"]
        self.steps = []
        replies = replies or {}

        def command(label, *args, **kw):
            self.steps.append(label)
            self.assertEqual(args[0], "/usr/bin/security")
            if label in fail:
                raise RuntimeError(label)
            if label == "restore keychains":
                self.assertEqual(args[2:], ("-d", "user", "-s", "/mock/first keychain", "/mock/second"))
            if label in replies:
                return replies[label]
            if label in ("negative control", "cleanup negative control"):
                return receipt(b"", 1)
            return receipt(self.original if label in ("user keychains", "restored keychains") else b"")

        self.inspect_path = Mock(side_effect=paths or [FileNotFoundError, FileNotFoundError])
        with patch.dict(trust.__wrapped__.__globals__, require_ci=Mock(), run=command), \
                patch("os.lstat", self.inspect_path), \
                patch("subprocess.run", side_effect=AssertionError("unexpected real command")):
            with trust(Path("/mock")):
                self.steps.append("body")
                if body_error:
                    raise body_error

    def test_normal_teardown(self):
        self.exercise()
        self.assertEqual(self.steps[-7:], ["body", *self.teardown])

    def test_exception_still_checks_restoration(self):
        for error in (RuntimeError("recorder"), KeyboardInterrupt(), SystemExit(7)):
            with self.subTest(error=type(error)):
                with self.assertRaises(type(error)) as ctx:
                    self.exercise(body_error=error)
                self.assertIs(ctx.exception, error)
                self.assertEqual(self.steps[-6:], self.teardown)

    def test_failed_setup_is_unwound(self):
        for label in ["temporary user keychain", "unlock temporary keychain", "select keychain",
                      "user SSL trust", "positive control"]:
            with self.subTest(label=label):
                with self.assertRaisesRegex(RuntimeError, label):
                    self.exercise(fail=[label])
                self.assertNotIn("body", self.steps)
                expected = self.teardown if label in ("user SSL trust", "positive control") else self.teardown[1:]
                self.assertEqual(self.steps[self.steps.index(label)+1:], expected)

    def test_teardown_steps_are_independent(self):
        for label in self.teardown:
            with self.subTest(label=label):
                with self.assertRaisesRegex(RuntimeError, label):
                    self.exercise(fail=[label])
                self.assertEqual(self.steps[-6:], self.teardown)

    def test_preserves_failure_chain(self):
        root = RuntimeError("recorder failed")
        with self.assertRaises(RuntimeError) as ctx:
            self.exercise(fail=self.teardown[:3], body_error=root)
        self.assertEqual(self.steps[-6:], self.teardown)
        error = ctx.exception
        for label in reversed(self.teardown[:3]):
            self.assertEqual(str(error), label)
            error = error.__context__
        self.assertIs(error, root)

    def test_refuses_existing_keychain(self):
        with self.assertRaises(RuntimeError):
            self.exercise(paths=[object()])
        self.assertNotIn("temporary user keychain", self.steps)
        self.assertNotIn("delete temporary keychain", self.steps)

    def test_unconfirmed_rejection_fails_closed(self):
        for label in ("negative control", "cleanup negative control"):
            for rc in (0, -9, 2):
                with self.subTest(label=label, rc=rc):
                    with self.assertRaises(RuntimeError) as ctx:
                        self.exercise(replies={label: receipt(b"", rc)})
                    self.assertNotIn("private", str(ctx.exception))
                    if label == "negative control":
                        self.assertNotIn("temporary user keychain", self.steps)
                    else:
                        self.assertEqual(self.steps[-6:], self.teardown)

    def test_search_list_mismatch_still_checks_trust(self):
        with self.assertRaisesRegex(RuntimeError, "not restored"):
            self.exercise(replies={"restored keychains": receipt(b'"/mock/second"\n')})
        self.assertEqual(self.steps[-6:], self.teardown)
        self.assertEqual(self.inspect_path.call_count, 2)

    def test_residual_and_unreadable_paths_block_success(self):
        for state, error in ((object(), RuntimeError), (PermissionError, PermissionError)):
            with self.subTest(error=error):
                with self.assertRaises(error):
                    self.exercise(paths=[FileNotFoundError, state])
                self.assertEqual(self.steps[-6:], self.teardown)
                self.assertEqual(self.inspect_path.call_count, 2)
