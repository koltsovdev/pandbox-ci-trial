#!/usr/bin/env python3
"""Check that concurrent mock contracts retain every test outcome."""
import importlib.util
from pathlib import Path
import threading
import os
import subprocess
import sys
import tempfile
import shlex
import unittest

spec = importlib.util.spec_from_file_location(
    "installer_contracts", Path(__file__).with_name("install-preflight_test.py"))
contracts = importlib.util.module_from_spec(spec)
spec.loader.exec_module(contracts)


class ParallelContracts(unittest.TestCase):
    def test_timeout_stops_owned_children_before_temporary_cleanup(self):
        neighbor = subprocess.Popen([sys.executable, "-c", "import time;time.sleep(60)"], start_new_session=True)
        def stop_neighbor():
            neighbor.terminate()
            neighbor.wait(timeout=2)
        self.addCleanup(stop_neighbor)
        for pty in (False, True):
            with self.subTest(pty=pty), tempfile.TemporaryDirectory(prefix="installer-child-timeout-") as directory:
                marker = Path(directory) / "child.pid"
                child = "import os,signal,time;from pathlib import Path;signal.signal(signal.SIGTERM,signal.SIG_IGN);Path(os.environ['CHILD_PID']).write_text(str(os.getpid()));time.sleep(60)"
                parent = "import subprocess,sys,time;subprocess.Popen([sys.executable,'-c',sys.argv[1]]);print('started',flush=True);time.sleep(60)"
                command = [sys.executable, "-c", parent, child]
                if pty:
                    command = ["script", "-q", "-e", "-c", shlex.join(command), "/dev/null"]
                with self.assertRaises(subprocess.TimeoutExpired):
                    contracts.run_bounded(command, env=dict(os.environ, CHILD_PID=str(marker)),
                                          stdin=subprocess.DEVNULL, timeout=0.5)
                self.assertIsNone(neighbor.poll(), "cleanup touched an unrelated process")
                self.assertTrue(marker.exists())
                pid = int(marker.read_text())
                state = Path(f"/proc/{pid}/stat")
                try:
                    observed = state.read_text()
                except (FileNotFoundError, ProcessLookupError):
                    # Reaping can remove /proc before open (ENOENT) or during read (ESRCH).
                    with self.assertRaises(ProcessLookupError):
                        os.kill(pid, 0)
                else:
                    # Linux can expose EXIT_DEAD while reaping an exited child.
                    # Both terminal states are safe; live/stopped states fail.
                    self.assertIn(observed.rsplit(") ", 1)[1].split()[0], ("Z", "X"),
                                  "owned child remained live after cleanup")

    def test_two_workers_overlap_and_are_joined(self):
        barrier = threading.Barrier(2, timeout=5)
        completed = []

        def check():
            barrier.wait()
            completed.append(threading.get_ident())

        result = contracts.run_parallel([unittest.FunctionTestCase(check) for _ in range(2)])
        self.assertTrue(result.wasSuccessful(), result.errors)
        self.assertEqual(result.testsRun, 2)
        self.assertEqual(len(set(completed)), 2)

    def test_failure_error_skip_and_unexpected_success_are_preserved(self):
        class Outcomes(unittest.TestCase):
            def test_failure(self):
                self.fail("failure sentinel")

            def test_error(self):
                raise RuntimeError("error sentinel")

            @unittest.skip("skip sentinel")
            def test_skip(self):
                pass

            @unittest.expectedFailure
            def test_expected_failure(self):
                self.fail("expected sentinel")

            @unittest.expectedFailure
            def test_unexpected_success(self):
                pass

        result = contracts.run_parallel(unittest.defaultTestLoader.loadTestsFromTestCase(Outcomes))
        self.assertEqual(result.testsRun, 5)
        self.assertFalse(result.wasSuccessful())
        for field in ("errors", "failures", "skipped", "expectedFailures", "unexpectedSuccesses"):
            self.assertEqual(len(getattr(result, field)), 1, field)
        self.assertIn("error sentinel", result.errors[0][1])
        self.assertIn("failure sentinel", result.failures[0][1])


if __name__ == "__main__":
    unittest.main()
