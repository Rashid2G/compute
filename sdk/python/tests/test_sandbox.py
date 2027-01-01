import base64
import json
import os
import threading
import unittest
from http.server import BaseHTTPRequestHandler, HTTPServer
from unittest import mock

from compute import (
    CommandExecutionError,
    Sandbox,
    SandboxNotFoundError,
)
from compute.sandbox import _resolve_api_key, _resolve_host


class _MockComputeHandler(BaseHTTPRequestHandler):
    def log_message(self, format, *args):
        return

    def _send_json(self, code, payload):
        body = json.dumps(payload).encode("utf-8")
        self.send_response(code)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    def do_POST(self):
        length = int(self.headers.get("Content-Length", "0"))
        raw = self.rfile.read(length) if length else b"{}"
        data = json.loads(raw.decode("utf-8"))

        if self.path == "/api/v1/sandboxes/sbx-missing/exec":
            self._send_json(404, {"code": "not_found", "message": "store: resource not found"})
            return

        if self.path == "/api/v1/sandboxes/sbx-1/exec":
            cmd = data.get("command") or []
            if "timeout" in " ".join(cmd):
                self._send_json(
                    200,
                    {
                        "exit_code": 0,
                        "timed_out": True,
                        "stdout": "",
                        "stderr": base64.b64encode(b"killed").decode("ascii"),
                    },
                )
                return
            self._send_json(
                200,
                {
                    "exit_code": 0,
                    "timed_out": False,
                    "stdout": base64.b64encode(b"hello\n").decode("ascii"),
                    "stderr": "",
                    "duration_ms": 12,
                },
            )
            return

        self._send_json(404, {"code": "not_found", "message": "not found"})


class TestPythonSDK(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        cls.server = HTTPServer(("127.0.0.1", 0), _MockComputeHandler)
        cls.port = cls.server.server_address[1]
        cls.base_url = f"http://127.0.0.1:{cls.port}"
        cls.thread = threading.Thread(target=cls.server.serve_forever, daemon=True)
        cls.thread.start()

    @classmethod
    def tearDownClass(cls):
        cls.server.shutdown()
        cls.server.server_close()

    def test_env_var_resolution(self):
        with mock.patch.dict(
            os.environ,
            {"COMPUTE_API_URL": "https://cp.example.com/", "COMPUTE_API_TOKEN": "tok-v1"},
            clear=True,
        ):
            self.assertEqual(_resolve_host(None), "https://cp.example.com")
            self.assertEqual(_resolve_api_key(None), "tok-v1")

    def test_exec_subresource_404_raises_sandbox_not_found(self):
        sbx = Sandbox.connect("sbx-missing", host=self.base_url, api_key="k")
        with self.assertRaises(SandboxNotFoundError):
            sbx.commands.run("echo hi")

    def test_exec_timeout_raises_when_check_true(self):
        sbx = Sandbox.connect("sbx-1", host=self.base_url, api_key="k")
        with self.assertRaises(CommandExecutionError):
            sbx.commands.run("timeout", check=True)
        res = sbx.commands.run("timeout", check=False)
        self.assertTrue(res.timed_out)
        self.assertEqual(res.exit_code, 0)

    def test_exec_passes_per_request_http_timeout(self):
        sbx = Sandbox.connect("sbx-1", host=self.base_url, api_key="k", timeout=5)
        with mock.patch.object(sbx, "_request", wraps=sbx._request) as spy:
            res = sbx.commands.run("echo hi", timeout=90)
            self.assertEqual(res.stdout, "hello\n")
            _, kwargs = spy.call_args
            self.assertEqual(kwargs.get("timeout"), 105)


if __name__ == "__main__":
    unittest.main()
