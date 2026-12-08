#!/usr/bin/env python3
"""BSD host primitives absent from macOS; never orchestrates Docker resources."""

import errno
import fcntl
import os
import socket
import sys


def main():
    action, *args = sys.argv[1:]
    if action == "lock":
        # FD is inherited from the installer. The lock belongs to its open file
        # description and survives this helper's exit until the parent closes it.
        fcntl.flock(int(args[0]), fcntl.LOCK_EX | fcntl.LOCK_NB)
    elif action == "session":
        # exec preserves PID: installer cancellation targets this entire group.
        os.setsid()
        os.execvp(args[0], args)
    elif action == "resolves-ipv4":
        socket.getaddrinfo(args[0], None, socket.AF_INET, socket.SOCK_STREAM)
    elif action == "port-in-use":
        for family, address in ((socket.AF_INET, "0.0.0.0"), (socket.AF_INET6, "::")):
            try:
                with socket.socket(family, socket.SOCK_STREAM) as probe:
                    probe.bind((address, int(args[0])))
            except OSError as error:
                if error.errno == errno.EADDRINUSE:
                    return 0
                if family == socket.AF_INET6 and error.errno in (
                    errno.EAFNOSUPPORT, errno.EADDRNOTAVAIL
                ):
                    continue
                raise
        return 1
    else:
        raise ValueError("unsupported host primitive")
    return 0


if __name__ == "__main__":
    try:
        sys.exit(main())
    except (OSError, ValueError, IndexError):
        # No paths, arguments, credentials or Docker output in primitive errors.
        print("host primitive unavailable: " + (sys.argv[1] if len(sys.argv) > 1 else "missing"), file=sys.stderr)
        sys.exit(2)
