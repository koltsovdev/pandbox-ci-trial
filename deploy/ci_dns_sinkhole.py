#!/usr/bin/env python3
"""A DNS forwarder that answers NXDOMAIN for denied names, for one CI Engine.

The clean-install job points its own Docker Engine at this resolver
("dns" in daemon.json), so every container of the run resolves through it:
the default bridge copies it into resolv.conf, and the embedded resolver of
user-defined networks forwards to it. A denied name and its subdomains get
NXDOMAIN; every other query is forwarded unchanged to the host's upstream and
its answer returned as is. It listens on an address containers can reach,
never on loopback, because Docker drops loopback servers from a container's
resolv.conf.

`serve` runs the resolver and appends one JSON line per denied query to
--log (time, client address, name and type only). `query` asks one server for one name and
prints {"name", "rcode", "answers"}; the job uses it to check the resolver
before the Engine starts.

For a disposable CI host only.
"""

import argparse
import json
import os
import socket
import socketserver
import struct
import sys
import threading
import time
from pathlib import Path

NXDOMAIN = 3
RCODES = {0: "NOERROR", 2: "SERVFAIL", 3: "NXDOMAIN", 5: "REFUSED"}
UPSTREAM_SECONDS = 5


def question(packet):
    """The first question's lower-case name, its type, and where the question ends."""
    if len(packet) < 12 or struct.unpack("!H", packet[4:6])[0] < 1:
        raise ValueError("no question")
    labels, offset = [], 12
    while True:
        if offset >= len(packet):
            raise ValueError("truncated name")
        length = packet[offset]
        offset += 1
        if length == 0:
            break
        if length & 0xC0:
            raise ValueError("compressed question name")
        labels.append(packet[offset:offset + length].decode("ascii", "replace").lower())
        offset += length
    if offset + 4 > len(packet):
        raise ValueError("truncated question")
    qtype = struct.unpack("!H", packet[offset:offset + 2])[0]
    return ".".join(labels), qtype, offset + 4


def denied(name, names):
    return any(name == item or name.endswith("." + item) for item in names)


def nxdomain(packet, end):
    """NXDOMAIN for the query: its ID, opcode and RD bit, RA set, the question only."""
    flags = struct.unpack("!H", packet[2:4])[0]
    flags = 0x8000 | (flags & 0x7900) | 0x0080 | NXDOMAIN
    return packet[:2] + struct.pack("!HHHHH", flags, 1, 0, 0, 0) + packet[12:end]


class Resolver:
    def __init__(self, upstream, names, log):
        self.upstream, self.names, self.log = upstream, names, log
        self.lock = threading.Lock()

    def answer(self, packet, forward, client=""):
        try:
            name, qtype, end = question(packet)
        except ValueError:
            return forward(packet)
        if not denied(name, self.names):
            return forward(packet)
        if self.log:
            line = json.dumps({"time": time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime()), "client": client,
                               "name": name, "type": qtype})
            with self.lock, open(self.log, "a", encoding="utf-8") as handle:
                handle.write(line + "\n")
        return nxdomain(packet, end)

    def udp(self, packet):
        with socket.socket(socket.AF_INET, socket.SOCK_DGRAM) as upstream:
            upstream.settimeout(UPSTREAM_SECONDS)
            upstream.sendto(packet, self.upstream)
            return upstream.recv(65535)

    def tcp(self, packet):
        with socket.create_connection(self.upstream, timeout=UPSTREAM_SECONDS) as upstream:
            upstream.sendall(struct.pack("!H", len(packet)) + packet)
            return framed(upstream)


def framed(connection):
    size = struct.unpack("!H", exactly(connection, 2))[0]
    return exactly(connection, size)


def exactly(connection, size):
    data = b""
    while len(data) < size:
        chunk = connection.recv(size - len(data))
        if not chunk:
            raise OSError("connection closed")
        data += chunk
    return data


def serve(listen, resolver):
    class UDPHandler(socketserver.BaseRequestHandler):
        def handle(self):
            packet, sock = self.request
            try:
                sock.sendto(resolver.answer(packet, resolver.udp, self.client_address[0]), self.client_address)
            except OSError:
                pass

    class TCPHandler(socketserver.BaseRequestHandler):
        def handle(self):
            self.request.settimeout(UPSTREAM_SECONDS)
            try:
                reply = resolver.answer(framed(self.request), resolver.tcp, self.client_address[0])
                self.request.sendall(struct.pack("!H", len(reply)) + reply)
            except OSError:
                pass

    socketserver.ThreadingUDPServer.allow_reuse_address = True
    socketserver.ThreadingTCPServer.allow_reuse_address = True
    servers = [socketserver.ThreadingUDPServer(listen, UDPHandler), socketserver.ThreadingTCPServer(listen, TCPHandler)]
    for server in servers:
        server.daemon_threads = True
        threading.Thread(target=server.serve_forever, daemon=True).start()
    print(f"ci-dns-sinkhole listening={listen[0]}:{listen[1]} upstream={resolver.upstream[0]}:{resolver.upstream[1]} "
          f"denied={','.join(resolver.names)}", flush=True)
    threading.Event().wait()


def host_upstream(path="/etc/resolv.conf"):
    for line in Path(path).read_text().splitlines():
        fields = line.split()
        if len(fields) >= 2 and fields[0] == "nameserver":
            return fields[1]
    raise SystemExit("no nameserver in " + path)


def query(server, name, qtype=1, timeout=5, port=53):
    """Ask one server for one name over UDP: its rcode name and answer count."""
    ident = int.from_bytes(os.urandom(2), "big")
    packet = struct.pack("!HHHHHH", ident, 0x0100, 1, 0, 0, 0)
    packet += b"".join(bytes([len(label)]) + label.encode("ascii") for label in name.split(".")) + b"\0"
    packet += struct.pack("!HH", qtype, 1)
    with socket.socket(socket.AF_INET, socket.SOCK_DGRAM) as sock:
        sock.settimeout(timeout)
        sock.sendto(packet, (server, port))
        reply = sock.recv(65535)
    if len(reply) < 12 or reply[:2] != packet[:2]:
        raise ValueError("unexpected DNS reply")
    flags, _, answers = struct.unpack("!HHH", reply[2:8])
    return {"name": name, "rcode": RCODES.get(flags & 0xF, str(flags & 0xF)), "answers": answers}


def main(argv=None):
    parser = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    commands = parser.add_subparsers(dest="command", required=True)
    run = commands.add_parser("serve")
    run.add_argument("--listen", required=True, help="IPv4 address that containers can reach")
    run.add_argument("--deny", action="append", required=True, help="a name denied with its subdomains")
    run.add_argument("--upstream", help="IPv4 upstream (default: the first nameserver of /etc/resolv.conf)")
    run.add_argument("--log", help="append one JSON line per denied query")
    run.add_argument("--port", type=int, default=53)
    ask = commands.add_parser("query")
    ask.add_argument("--server", required=True)
    ask.add_argument("--port", type=int, default=53)
    ask.add_argument("name")
    args = parser.parse_args(argv)
    if args.command == "query":
        try:
            print(json.dumps(query(args.server, args.name, port=args.port), sort_keys=True))
        except (OSError, ValueError) as error:
            print(json.dumps({"name": args.name, "error": type(error).__name__}, sort_keys=True))
            return 1
        return 0
    names = [item.lower().rstrip(".") for item in args.deny]
    serve((args.listen, args.port), Resolver((args.upstream or host_upstream(), 53), names, args.log))
    return 0


if __name__ == "__main__":
    sys.exit(main())
