#!/usr/bin/env python3
"""Real process/FD/socket tests; these do not assert native Desktop support."""
import os
from pathlib import Path
import signal
import socket
import subprocess
import sys
import tempfile
import unittest

HELPER = str(Path(__file__).with_name("host-adapter.py"))


class HostPrimitives(unittest.TestCase):
    def test_lock_survives_helper_and_releases_with_installer(self):
        with tempfile.TemporaryDirectory() as directory:
            lock = directory + "/lock"
            holder = subprocess.Popen(
                ["bash", "-c", 'exec 9>"$1"; "$2" "$3" lock 9 || exit; echo locked; read -r release',
                 "bash", lock, sys.executable, HELPER],
                stdin=subprocess.PIPE, stdout=subprocess.PIPE, text=True,
            )
            try:
                self.assertEqual(holder.stdout.readline().strip(), "locked")
                command = ["bash", "-c", 'exec 9>"$1"; "$2" "$3" lock 9',
                           "bash", lock, sys.executable, HELPER]
                self.assertNotEqual(subprocess.run(command, capture_output=True).returncode, 0)
                holder.communicate("release\n", timeout=5)
                self.assertEqual(subprocess.run(command, capture_output=True).returncode, 0)
            finally:
                if holder.poll() is None:
                    holder.kill()
                holder.communicate(timeout=5)

    def test_session_exec_keeps_pid_and_group_cancellation_reaches_children(self):
        process = subprocess.Popen(
            [sys.executable, HELPER, "session", "bash", "-c",
             'trap "exit 0" TERM; sleep 30 & child=$!; echo "$$ $child"; wait "$child"'],
            stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True,
        )
        try:
            leader, child = map(int, process.stdout.readline().split())
            self.assertEqual(leader, process.pid)
            self.assertEqual(os.getpgid(child), leader)
            os.killpg(process.pid, signal.SIGTERM)
            process.communicate(timeout=5)
        finally:
            if process.poll() is None:
                os.killpg(process.pid, signal.SIGKILL)
            process.communicate(timeout=5)

    def test_port_probe_detects_listener_and_free_port(self):
        with socket.socket() as listener:
            listener.bind(("127.0.0.1", 0))
            listener.listen()
            port = str(listener.getsockname()[1])
            command = [sys.executable, HELPER, "port-in-use", port]
            self.assertEqual(subprocess.run(command).returncode, 0)
        self.assertEqual(subprocess.run(command).returncode, 1)

    def test_lookup_and_invalid_primitive_fail_closed(self):
        self.assertEqual(subprocess.run([sys.executable, HELPER, "resolves-ipv4", "localhost"]).returncode, 0)
        self.assertNotEqual(subprocess.run([sys.executable, HELPER, "lock", "9999"], capture_output=True).returncode, 0)
        self.assertNotEqual(subprocess.run([sys.executable, HELPER, "port-in-use", "-1"], capture_output=True).returncode, 0)


if __name__ == "__main__":
    unittest.main()
