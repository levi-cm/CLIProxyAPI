"""Small blocking WebSocket client for the isolated lab's HTTP/1.1 fixture."""
import base64
from hashlib import sha1
from http.client import parse_headers
import json
import os
import socket
import struct


class UpgradeError(RuntimeError):
    def __init__(self, status):
        super().__init__(f"WebSocket upgrade returned HTTP {status}")
        self.status = status


class WebSocket:
    def __init__(self, host, port, path, key):
        self.socket = socket.create_connection((host, port), timeout=12)
        self.reader = self.socket.makefile("rb")
        nonce = base64.b64encode(os.urandom(16)).decode()
        try:
            self.socket.sendall((
                f"GET {path} HTTP/1.1\r\nHost: {host}:{port}\r\n"
                f"Authorization: Bearer {key}\r\nConnection: Upgrade\r\nUpgrade: websocket\r\n"
                f"Sec-WebSocket-Version: 13\r\nSec-WebSocket-Key: {nonce}\r\n\r\n"
            ).encode())
            status = self.reader.readline().split()
            headers = parse_headers(self.reader)
            accept = base64.b64encode(sha1(
                (nonce + "258EAFA5-E914-47DA-95CA-C5AB0DC85B11").encode()
            ).digest()).decode()
            code = int(status[1]) if len(status) >= 2 and status[1].isdigit() else 0
            if code != 101:
                raise UpgradeError(code)
            if headers.get("Sec-WebSocket-Accept") != accept:
                raise RuntimeError("WebSocket upgrade returned an invalid accept header")
        except BaseException:
            self.close()
            raise

    def close(self):
        self.reader.close()
        self.socket.close()

    def __enter__(self):
        return self

    def __exit__(self, *_):
        self.close()

    def send(self, opcode, payload):
        mask = os.urandom(4)
        length = len(payload)
        header = bytes((0x80 | opcode, 0x80 | min(length, 126)))
        if length >= 126:
            header += struct.pack("!H", length)
        masked = bytes(value ^ mask[index % 4] for index, value in enumerate(payload))
        self.socket.sendall(header + mask + masked)

    def turn(self, tokens):
        self.send(1, json.dumps({"type": "response.create", "model": "lab-small",
                                 "input": [{"type": "message", "role": "user", "content": [
                                     {"type": "input_text", "text": "fixture"}]}],
                                 "max_output_tokens": tokens}).encode())

    def receive(self):
        while True:
            head = self.reader.read(2)
            if not head:
                return "plain_close", {}
            if len(head) != 2 or not head[0] & 0x80 or head[1] & 0x80:
                raise RuntimeError("Unexpected fixture WebSocket frame")
            opcode, length = head[0] & 0x0f, head[1] & 0x7f
            if length >= 126:
                size = 2 if length == 126 else 8
                length = int.from_bytes(self.reader.read(size), "big")
            if length > 1_000_000:
                raise RuntimeError("Oversized fixture WebSocket frame")
            data = self.reader.read(length)
            if len(data) != length:
                raise RuntimeError("Incomplete fixture WebSocket frame")
            if opcode == 8:
                return "close_frame", {"code": int.from_bytes(data[:2], "big")}
            if opcode == 9:
                self.send(10, data)
            if opcode == 1:
                payload = json.loads(data)
                return payload["type"], payload
