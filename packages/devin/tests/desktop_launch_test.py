"""Check that Desktop starts only after its own portal is ready."""

from contextlib import redirect_stderr
from http.server import BaseHTTPRequestHandler, HTTPServer
from io import StringIO
from pathlib import Path
import sys
from tempfile import TemporaryDirectory
from threading import Thread
from types import SimpleNamespace
import unittest

sys.path.insert(0, str(Path(__file__).resolve().parents[1] / "scripts"))
from desktop_launch import LoopbackEndpoint, supervise


class ForeignHealthHandler(BaseHTTPRequestHandler):
    def do_GET(self):
        self.send_response(200)
        self.end_headers()

    def log_message(self, *args):
        pass


@unittest.skipUnless(sys.platform == "linux", "Desktop launcher is Linux-only")
class DesktopLaunchTest(unittest.TestCase):
    def launch(self, port, portal_code):
        with TemporaryDirectory() as directory:
            marker = Path(directory) / "desktop-started"
            plan = SimpleNamespace(
                prepared=SimpleNamespace(base_dir=directory),
                portal_argv=(sys.executable, "-IB", "-c", portal_code),
                portal_env={"PATH": "/usr/bin:/bin"},
                listen=LoopbackEndpoint("127.0.0.1", port, f"127.0.0.1:{port}"),
                web_listen=None,
                desktop_argv=(sys.executable, "-IB", "-c",
                              "import pathlib,sys; pathlib.Path(sys.argv[1]).touch()", str(marker)),
                desktop_env={"HOME": directory},
                health_timeout=2.0,
                shutdown_timeout=1.0,
            )
            with redirect_stderr(StringIO()):
                result = supervise(plan)
            return result, marker.exists()

    def test_foreign_health_response_does_not_start_desktop(self):
        with HTTPServer(("127.0.0.1", 0), ForeignHealthHandler) as server:
            thread = Thread(target=server.serve_forever, kwargs={"poll_interval": 0.02})
            thread.start()
            try:
                result = self.launch(server.server_port, "import time; time.sleep(10)")
            finally:
                server.shutdown()
                thread.join()
        self.assertEqual(result, (1, False))

    def test_owned_readiness_starts_desktop(self):
        result = self.launch(0, "import os,sys,time; fd=int(sys.argv[-1]); "
                             "os.write(fd, b'\\x01'); os.close(fd); time.sleep(10)")
        self.assertEqual(result, (0, True))
