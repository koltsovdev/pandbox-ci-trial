import json
import socket
import socketserver
import struct
import tempfile
import threading
import unittest
from pathlib import Path

import ci_dns_sinkhole as sinkhole


def free_port():
    with socket.socket(socket.AF_INET, socket.SOCK_DGRAM) as udp:
        udp.bind(("127.0.0.1", 0))
        port = udp.getsockname()[1]
    return port


class Upstream:
    """A fake upstream that answers every query with NOERROR and one counted answer."""

    def __init__(self):
        self.names = []
        upstream = self

        def reply(packet):
            name, _, end = sinkhole.question(packet)
            upstream.names.append(name)
            flags = 0x8180
            return packet[:2] + struct.pack("!HHHHH", flags, 1, 1, 0, 0) + packet[12:end]

        class UDP(socketserver.BaseRequestHandler):
            def handle(self):
                packet, sock = self.request
                sock.sendto(reply(packet), self.client_address)

        class TCP(socketserver.BaseRequestHandler):
            def handle(self):
                answer = reply(sinkhole.framed(self.request))
                self.request.sendall(struct.pack("!H", len(answer)) + answer)

        self.udp = socketserver.ThreadingUDPServer(("127.0.0.1", 0), UDP)
        port = self.udp.server_address[1]
        socketserver.ThreadingTCPServer.allow_reuse_address = True
        self.tcp = socketserver.ThreadingTCPServer(("127.0.0.1", port), TCP)
        self.address = ("127.0.0.1", port)
        for server in (self.udp, self.tcp):
            threading.Thread(target=server.serve_forever, daemon=True).start()

    def close(self):
        for server in (self.udp, self.tcp):
            server.shutdown()
            server.server_close()


class SinkholeTest(unittest.TestCase):
    def setUp(self):
        self.upstream = Upstream()
        self.addCleanup(self.upstream.close)
        self.log = Path(tempfile.mkdtemp()) / "denied.jsonl"
        self.port = free_port()
        resolver = sinkhole.Resolver(self.upstream.address, ["api.github.com"], str(self.log))
        threading.Thread(target=sinkhole.serve, args=(("127.0.0.1", self.port), resolver), daemon=True).start()
        for _ in range(50):
            try:
                sinkhole.query("127.0.0.1", "ready.example", port=self.port, timeout=0.2)
                break
            except OSError:
                continue

    def ask(self, name):
        return sinkhole.query("127.0.0.1", name, port=self.port)

    def test_denied_name_and_subdomain_get_nxdomain_and_are_logged(self):
        self.assertEqual(self.ask("api.github.com"), {"name": "api.github.com", "rcode": "NXDOMAIN", "answers": 0})
        self.assertEqual(self.ask("Uploads.API.GitHub.com")["rcode"], "NXDOMAIN")
        self.assertNotIn("api.github.com", self.upstream.names)
        logged = [json.loads(line) for line in self.log.read_text().splitlines()]
        self.assertEqual([(row["client"], row["name"], row["type"]) for row in logged],
                         [("127.0.0.1", "api.github.com", 1), ("127.0.0.1", "uploads.api.github.com", 1)])

    def test_other_names_are_forwarded_unchanged(self):
        for name in ("github.com", "release-assets.githubusercontent.com", "notapi.github.com", "registry.npmjs.org"):
            self.assertEqual(self.ask(name), {"name": name, "rcode": "NOERROR", "answers": 1})
        self.assertEqual(self.upstream.names[-4:], ["github.com", "release-assets.githubusercontent.com",
                                                     "notapi.github.com", "registry.npmjs.org"])

    def test_tcp_queries_follow_the_same_rule(self):
        def over_tcp(name):
            packet = struct.pack("!HHHHHH", 7, 0x0100, 1, 0, 0, 0)
            packet += b"".join(bytes([len(label)]) + label.encode() for label in name.split(".")) + b"\0\0\1\0\1"
            with socket.create_connection(("127.0.0.1", self.port), timeout=5) as connection:
                connection.sendall(struct.pack("!H", len(packet)) + packet)
                reply = sinkhole.framed(connection)
            return reply[:2], struct.unpack("!H", reply[2:4])[0] & 0xF

        self.assertEqual(over_tcp("api.github.com"), (struct.pack("!H", 7), sinkhole.NXDOMAIN))
        self.assertEqual(over_tcp("gitlab.com"), (struct.pack("!H", 7), 0))

    def test_nxdomain_keeps_id_opcode_and_recursion_desired(self):
        query = struct.pack("!HHHHHH", 0xBEEF, 0x0100, 1, 0, 1, 1) + b"\3api\6github\3com\0\0\1\0\1" + b"\0" * 11
        _, _, end = sinkhole.question(query)
        reply = sinkhole.nxdomain(query, end)
        self.assertEqual(reply[:2], b"\xbe\xef")
        self.assertEqual(struct.unpack("!HHHHH", reply[2:12]), (0x8183, 1, 0, 0, 0))
        self.assertEqual(reply[12:], query[12:end])


if __name__ == "__main__":
    unittest.main()
