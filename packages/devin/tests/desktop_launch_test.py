"""Check Desktop portal readiness, Darwin profile/launcher invariants, and Linux parity."""

from contextlib import closing, redirect_stderr
from dataclasses import replace
import fcntl
import hashlib
from http.server import BaseHTTPRequestHandler, HTTPServer
from io import StringIO
import json
import os
from pathlib import Path
import plistlib
import shutil
import sqlite3
import sys
from tempfile import TemporaryDirectory
from threading import Thread
from types import SimpleNamespace
import unittest
from unittest import mock

sys.path.insert(0, str(Path(__file__).resolve().parents[1] / "scripts"))
from desktop_launch import (
    ENROLLMENT_EXTENSION,
    LOCAL_SETTINGS_EXTENSION_FOLDER,
    LOCAL_SETTINGS_SHA256,
    LoopbackEndpoint,
    build_launch_plan,
    supervise,
    validate_darwin_launch_manifest,
    validate_extra_desktop_args,
    validate_launch_manifest,
)
from prepare_desktop import GUARD, MANAGED_WORKBENCH, prepare_darwin_app


GATEWAY_URL = "http://127.0.0.1:3425"
GATEWAY_KEY = "gw-secret-key-0123456789abcdef0123456789"
CLIENT_KEY = "cl-secret-key-fedcba9876543210fedcba9876"
LOGIN_CODE = "ott$" + "a1b2c3d4" * 8


def make_stub_executable(path: Path, body: str = "#!/bin/sh\nexit 0\n") -> Path:
    path.write_text(body, encoding="utf-8")
    path.chmod(0o755)
    return path


def make_darwin_bundle(
    root: Path,
    *,
    version: str = "3.15.14",
    commit: str = "cfa79668e1a5e000e036cea74fc23449b0aedec3",
    identifier: str = "com.exafunction.windsurf",
    executable_name: str = "Devin",
    bootstrap_bytes: bytes | None = None,
    executable_body: str = "#!/bin/sh\nexit 0\n",
) -> Path:
    bundle = root / "Devin.app"
    contents = bundle / "Contents"
    macos = contents / "MacOS"
    app = contents / "Resources/app"
    (macos).mkdir(parents=True)
    (app / "out").mkdir(parents=True)
    (app / "extensions/windsurf-auth/dist").mkdir(parents=True)
    (app / "extensions/windsurf/dist").mkdir(parents=True)
    (contents / "Info.plist").write_bytes(plistlib.dumps({
        "CFBundleIdentifier": identifier,
        "CFBundleExecutable": executable_name,
        "CFBundleShortVersionString": version,
    }))
    make_stub_executable(macos / executable_name, executable_body)
    (app / "product.json").write_text(json.dumps({
        "nameShort": "Devin",
        "windsurfVersion": version,
        "commit": commit,
        "dataFolderName": ".devin",
        "sharedDataFolderName": ".devin-shared",
    }), encoding="utf-8")
    raw_bootstrap = (
        b"/*head*/" + GUARD + b"JSON.parse(data)}catch{}}/*tail*/"
        if bootstrap_bytes is None else bootstrap_bytes
    )
    (app / "out/bootstrap-fork.js").write_bytes(raw_bootstrap)
    (app / "extensions/windsurf-auth/dist/extension.js").write_text("/* auth */", encoding="utf-8")
    (app / "extensions/windsurf/dist/extension.js").write_text("/* ext */", encoding="utf-8")
    return bundle


def hash_tree(root: Path) -> dict[str, str]:
    digests: dict[str, str] = {}
    for path in sorted(root.rglob("*")):
        if path.is_file():
            digests[str(path.relative_to(root))] = hashlib.sha256(path.read_bytes()).hexdigest()
    return digests


def make_linux_prepared_profile(root: Path) -> Path:
    base = root / "linux-profile"
    base.mkdir(mode=0o700)
    app = base / "app"
    (app / "resources/app/out").mkdir(parents=True)
    make_stub_executable(app / "devin-desktop")
    bootstrap = app / "resources/app/out/bootstrap-fork.js"
    bootstrap.write_bytes(b"/*head*/" + GUARD + b"/*tail*/")
    node_modules = base / "node-modules"
    node_modules.mkdir()
    profile = base / "profile"
    user = profile / "User"
    extensions = base / "extensions"
    dirs = {
        "HOME": "home",
        "XDG_CONFIG_HOME": "config",
        "XDG_CACHE_HOME": "cache",
        "XDG_DATA_HOME": "data",
        "XDG_STATE_HOME": "state",
        "XDG_RUNTIME_DIR": "runtime",
        "TMPDIR": "tmp",
    }
    writable = [profile, extensions, *(base / name for name in dirs.values())]
    for path in writable:
        path.mkdir(mode=0o700)
    user.mkdir(mode=0o700)
    (user / "settings.json").write_text(json.dumps({
        "codeium.apiServerUrl": "http://localhost:50001",
        "codeium.inferenceApiServerUrl": "http://localhost:50001",
        "codeiumDev.website": "http://localhost:3001",
        "devin.acp.enabledAgents": {"devin-cli": True, "devin-cloud": False},
    }), encoding="utf-8")
    marker = extensions / LOCAL_SETTINGS_EXTENSION_FOLDER
    marker.mkdir(mode=0o700)
    (marker / "package.json").write_text(json.dumps({
        "name": "codeium-dev",
        "publisher": "Codeium",
        "version": "0.0.1",
        "displayName": "Magpie Local Settings",
        "engines": {"vscode": "^1.0.0"},
    }, sort_keys=True) + "\n", encoding="utf-8")
    launch = {
        "executable": "/published/devin-desktop",
        "argv": [
            f"--user-data-dir={profile}",
            f"--extensions-dir={extensions}",
        ],
        "environment": {k: str(base / v) for k, v in dirs.items()},
        "readOnlyBinds": [
            [str(app), "/published"],
            [str(bootstrap), "/published/resources/app/out/bootstrap-fork.js"],
            [str(node_modules), "/published/resources/app/node_modules"],
        ],
        "readWriteBinds": [[str(p), str(p)] for p in writable],
    }
    launch_path = base / "launch.json"
    launch_path.write_text(json.dumps(launch, indent=2) + "\n", encoding="utf-8")
    return launch_path


class ForeignHealthHandler(BaseHTTPRequestHandler):
    def do_GET(self):
        self.send_response(200)
        self.end_headers()

    def log_message(self, *args):
        pass


@unittest.skipUnless(sys.platform in ("linux", "darwin"), "Desktop launcher targets Linux and macOS")
class DesktopLaunchTest(unittest.TestCase):
    def launch(self, port, portal_code):
        with TemporaryDirectory() as directory:
            marker = Path(directory) / "desktop-started"
            plan = SimpleNamespace(
                prepared=SimpleNamespace(base_dir=directory, environment={"HOME": directory}),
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


class DarwinDesktopProfileAndLauncherTest(unittest.TestCase):
    def setUp(self):
        self._tmp = TemporaryDirectory(dir="/tmp", prefix="mp-dv-")
        self.root = Path(self._tmp.name).resolve()
        self.bundle = make_darwin_bundle(self.root)
        workbench = self.bundle / MANAGED_WORKBENCH
        workbench.parent.mkdir(parents=True)
        workbench.write_bytes(b"managed workbench fixture")
        self.enterContext(mock.patch(
            "prepare_desktop.MANAGED_WORKBENCH_SHA256", hashlib.sha256(workbench.read_bytes()).hexdigest(),
        ))
        self.profile_dir = self.root / "p"
        self.portal = make_stub_executable(self.root / "desktop-portal")
        self.caller_home = self.root / "caller-home"
        self.caller_home.mkdir()
        self.login_home = self.root / "login-home"
        self.login_home.mkdir()
        self.enterContext(mock.patch("pwd.getpwuid", return_value=SimpleNamespace(pw_dir=str(self.login_home))))
        self.caller_env = {
            "HOME": str(self.caller_home),
            "PATH": f"{self.caller_home}/bin:/usr/bin:/bin",
            "USER": "tester",
            "LANG": "en_US.UTF-8",
            "HTTP_PROXY": "http://proxy.corp.invalid:8080",
            "HTTPS_PROXY": "http://proxy.corp.invalid:8080",
            "http_proxy": "http://proxy.corp.invalid:8080",
            "https_proxy": "http://proxy.corp.invalid:8080",
            "ALL_PROXY": "socks5://proxy.corp.invalid:1080",
            "NO_PROXY": "corp.internal",
            "VSCODE_DEV": "1",
            "SSH_AUTH_SOCK": "/tmp/fake-ssh.sock",
            "MAGPIE_GATEWAY_KEY": GATEWAY_KEY,
            "DEVIN_API_KEY": "secret-devin",
            "OPENAI_API_KEY": "secret-openai",
            "ANTHROPIC_API_KEY": "secret-anthropic",
        }

    def tearDown(self):
        self._tmp.cleanup()

    def test_prepare_darwin_app_preserves_bundle_and_builds_persistent_profile(self):
        before = hash_tree(self.bundle)
        prepare_darwin_app(self.bundle, self.profile_dir)
        self.assertEqual(hash_tree(self.bundle), before)

        launch = json.loads((self.profile_dir / "launch.json").read_text(encoding="utf-8"))
        self.assertEqual(launch["platform"], "darwin")
        self.assertEqual(launch["executable"], str(self.bundle / "Contents/MacOS/Devin"))
        self.assertEqual(launch["bundle"]["identifier"], "com.exafunction.windsurf")
        self.assertEqual(launch["bundle"]["version"], "3.15.14")
        self.assertEqual(
            launch["bundle"]["bootstrapForkSHA256"],
            hashlib.sha256((self.bundle / "Contents/Resources/app/out/bootstrap-fork.js").read_bytes()).hexdigest(),
        )
        self.assertNotIn("--use-inmemory-secretstorage", launch["argv"])
        self.assertIn("--force-disable-user-env", launch["argv"])
        self.assertIn(f"--shared-data-dir={self.profile_dir / 'shared-data'}", launch["argv"])
        self.assertIn(f"--crash-reporter-directory={self.profile_dir / 'crash-dumps'}", launch["argv"])

        marker = self.profile_dir / "extensions" / LOCAL_SETTINGS_EXTENSION_FOLDER / "package.json"
        self.assertEqual(hashlib.sha256(marker.read_bytes()).hexdigest(), LOCAL_SETTINGS_SHA256)
        settings = json.loads((self.profile_dir / "profile/User/settings.json").read_text(encoding="utf-8"))
        self.assertEqual(settings["devin.acp.enabledAgents"], {"devin-cli": True, "devin-cloud": False})
        self.assertFalse(settings["devin.acp.remoteHosts.enabled"])
        self.assertFalse(settings["devin.acp.remoteHosts.autoConnect"])

        state = self.profile_dir / "profile/User/globalStorage/state.vscdb"
        self.assertEqual(state.stat().st_mode & 0o777, 0o600)
        with closing(sqlite3.connect(state)) as db:
            self.assertEqual(db.execute("SELECT key, value FROM ItemTable").fetchall(), [
                ("devin.acp.devinCloudForceEnableMigrationComplete", "true"),
            ])
        with self.assertRaises(FileExistsError):
            prepare_darwin_app(self.bundle, self.profile_dir)

    def test_prepare_darwin_app_rejects_bad_bundle_and_long_sun_path_without_leaving_output(self):
        symlink_app = self.root / "Symlink.app"
        symlink_app.symlink_to(self.bundle)
        with self.assertRaisesRegex(ValueError, "symlink"):
            prepare_darwin_app(symlink_app, self.profile_dir)
        self.assertFalse(self.profile_dir.exists())

        patched_bundle = make_darwin_bundle(
            self.root / "patched",
            bootstrap_bytes=b"if(e){try{globalThis._VSCODE_NLS_MESSAGES=JSON.parse(x)}catch{}}",
        )
        with self.assertRaisesRegex(ValueError, "unmodified NLS guard"):
            prepare_darwin_app(patched_bundle, self.profile_dir)
        self.assertFalse(self.profile_dir.exists())

        long_dir = self.root / ("x" * 70) / "profile-root"
        long_dir.parent.mkdir(parents=True)
        with self.assertRaisesRegex(ValueError, "104-byte sun_path"):
            prepare_darwin_app(self.bundle, long_dir)
        self.assertFalse(long_dir.exists())

    def test_darwin_first_run_and_persistent_relaunch_without_login_code(self):
        prepare_darwin_app(self.bundle, self.profile_dir)
        launch_path = self.profile_dir / "launch.json"

        # First launch: enrollment with login code, default persistent secret storage (Keychain-backed).
        first_plan = build_launch_plan(
            launch_path=launch_path,
            gateway_url_raw=GATEWAY_URL,
            gateway_key=GATEWAY_KEY,
            client_key=CLIENT_KEY,
            login_code=LOGIN_CODE,
            portal_path=self.portal,
            caller_env=self.caller_env,
            platform="darwin",
        )
        self.assertIsNone(first_plan.bwrap_path)
        self.assertEqual(first_plan.desktop_argv[0], str(self.bundle / "Contents/MacOS/Devin"))
        self.assertIn("--force-disable-user-env", first_plan.desktop_argv)
        self.assertIn("--no-proxy-server", first_plan.desktop_argv)
        self.assertNotIn("--use-inmemory-secretstorage", first_plan.desktop_argv)
        self.assertIn("--web-listen", first_plan.portal_argv)
        self.assertEqual(first_plan.portal_env["MAGPIE_DEVIN_DESKTOP_LOGIN_CODE"], LOGIN_CODE)

        # Persistent Desktop gets the OS login home for Keychain; data stays in the prepared profile.
        self.assertEqual(first_plan.desktop_env["HOME"], str(self.login_home))
        self.assertEqual(first_plan.prepared.environment["HOME"], str(self.profile_dir / "home"))
        self.assertIn(f"--user-data-dir={self.profile_dir / 'profile'}", first_plan.desktop_argv)
        self.assertEqual(first_plan.desktop_env["TMPDIR"], str(self.profile_dir / "tmp"))
        self.assertNotEqual(first_plan.desktop_env["HOME"], str(self.caller_home))
        self.assertEqual(first_plan.desktop_env["PATH"], "/usr/bin:/bin:/usr/sbin:/sbin")
        self.assertNotIn(str(self.caller_home), first_plan.desktop_env["PATH"])
        self.assertEqual(first_plan.desktop_env["NO_PROXY"], "localhost,127.0.0.1,::1")
        self.assertEqual(first_plan.desktop_env["no_proxy"], "localhost,127.0.0.1,::1")
        for forbidden in (
            "HTTP_PROXY", "HTTPS_PROXY", "http_proxy", "https_proxy", "ALL_PROXY",
            "VSCODE_DEV", "SSH_AUTH_SOCK", "MAGPIE_GATEWAY_KEY",
            "DEVIN_API_KEY", "OPENAI_API_KEY", "ANTHROPIC_API_KEY",
        ):
            self.assertNotIn(forbidden, first_plan.desktop_env)

        # Simulate post-first-run state written by Desktop:
        # VS Code writes extensions/extensions.json and encrypted session rows in state.vscdb.
        (self.profile_dir / "extensions/extensions.json").write_text(json.dumps([
            {"identifier": {"id": "codeium.codeium-dev"}, "version": "0.0.1"}
        ]), encoding="utf-8")
        state_path = self.profile_dir / "profile/User/globalStorage/state.vscdb"
        with closing(sqlite3.connect(state_path)) as db, db:
            db.execute("INSERT INTO ItemTable (key, value) VALUES (?, ?)",
                       ("secret://{\"extensionId\":\"codeium.windsurf-auth\",\"key\":\"windsurf_auth.sessions\"}",
                        "{\"type\":\"Buffer\",\"data\":[1,2,3]}"))

        # Normal relaunch without login_code (persisted session in Keychain + state.vscdb).
        with mock.patch("desktop_launch._darwin_auto_enrollment", return_value=True):
            relaunch_plan = build_launch_plan(
                launch_path=launch_path,
                gateway_url_raw=GATEWAY_URL,
                gateway_key=GATEWAY_KEY,
                client_key=CLIENT_KEY,
                login_code="",
                portal_path=self.portal,
                caller_env=self.caller_env,
                platform="darwin",
            )
        self.assertIsNone(relaunch_plan.prepared.enrollment_dir)
        self.assertIsNone(relaunch_plan.web_listen)
        self.assertNotIn("--web-listen", relaunch_plan.portal_argv)
        self.assertNotIn("MAGPIE_DEVIN_DESKTOP_LOGIN_CODE", relaunch_plan.portal_env)
        self.assertNotIn("--use-inmemory-secretstorage", relaunch_plan.desktop_argv)

        # Verify relaunch works end-to-end through supervise with stub portal and stub Desktop.
        marker = self.root / "relaunched.json"
        stub_portal_code = (
            "import os,sys,time; fd=int(sys.argv[-1]); "
            "os.write(fd, b'\\x01'); os.close(fd); time.sleep(10)"
        )
        stub_desktop_code = (
            "import json,os,pathlib,sys; "
            f"pathlib.Path({str(marker)!r}).write_text(json.dumps("
            "{'home': os.environ.get('HOME'), 'cwd': os.getcwd(), "
            "'proxy': os.environ.get('HTTP_PROXY'), 'argv': sys.argv[1:]}))"
        )
        sup_plan = SimpleNamespace(
            prepared=relaunch_plan.prepared,
            portal_argv=(sys.executable, "-IB", "-c", stub_portal_code, "--ready-fd"),
            portal_env={"PATH": "/usr/bin:/bin"},
            listen=relaunch_plan.listen,
            web_listen=relaunch_plan.web_listen,
            desktop_argv=(sys.executable, "-IB", "-c", stub_desktop_code, *relaunch_plan.desktop_argv[1:]),
            desktop_env=relaunch_plan.desktop_env,
            health_timeout=2.0,
            shutdown_timeout=1.0,
        )
        with redirect_stderr(StringIO()):
            code = supervise(sup_plan)
        self.assertEqual(code, 0)
        observed = json.loads(marker.read_text(encoding="utf-8"))
        self.assertEqual(observed["home"], str(self.login_home))
        self.assertEqual(observed["cwd"], str(self.profile_dir / "home"))
        self.assertIsNone(observed["proxy"])
        self.assertNotIn("--use-inmemory-secretstorage", observed["argv"])

    def test_darwin_prepared_profile_enrolls_without_operator_code(self):
        before = hash_tree(self.bundle)
        prepare_darwin_app(self.bundle, self.profile_dir, managed=True)
        self.assertEqual(hash_tree(self.bundle), before)
        user = self.profile_dir / "profile/User"
        settings = json.loads((user / "settings.json").read_text())
        self.assertEqual(settings["workbench.startupEditor"], "none")
        with closing(sqlite3.connect(user / "globalStorage/state.vscdb")) as database:
            self.assertEqual(dict(database.execute("SELECT key, value FROM ItemTable")), {
                "devin.acp.devinCloudForceEnableMigrationComplete": "true",
                "windsurfOnboarding": "true",
            })
        directory = self.profile_dir / "extensions" / ENROLLMENT_EXTENSION
        manifest = json.loads((directory / "package.json").read_text(encoding="utf-8"))
        self.assertTrue(manifest["capabilities"]["untrustedWorkspaces"]["supported"])
        original_script = (directory / "desktop_enroll.js").read_bytes()
        self.assertTrue(original_script)
        with mock.patch("desktop_launch._darwin_auto_enrollment", return_value=True):
            plan = build_launch_plan(
                launch_path=self.profile_dir / "launch.json",
                gateway_url_raw=GATEWAY_URL,
                gateway_key=GATEWAY_KEY,
                client_key=CLIENT_KEY,
                portal_path=self.portal,
                caller_env=self.caller_env,
                platform="darwin",
            )
        self.assertEqual(plan.prepared.enrollment_dir, directory)
        code = plan.portal_env["MAGPIE_DEVIN_DESKTOP_LOGIN_CODE"]
        self.assertRegex(code, r"^ott\$[0-9a-f]{64}$")
        self.assertNotIn(code, repr(plan.desktop_argv))
        self.assertNotIn(code, repr(plan.desktop_env))
        self.assertIsNone(plan.web_listen)
        (directory / "request.json").write_text("interrupted request")
        (directory / "refused").touch()
        (directory / ".DS_Store").touch()
        portal = "import os, sys, time; fd=int(sys.argv[-1]); os.write(fd,b'\\x01'); os.close(fd); time.sleep(10)"
        desktop = """
import json, os
from pathlib import Path
directory = Path(__import__('sys').argv[1])
request = directory / 'request.json'
assert request.stat().st_mode & 0o777 == 0o600
assert directory.stat().st_mode & 0o777 == 0o700
payload = json.loads(request.read_text())
assert payload['port'] == 50001
assert len(payload['code']) == 68
assert 'MAGPIE_DEVIN_DESKTOP_LOGIN_CODE' not in os.environ
request.unlink()
(directory / 'enrolled').touch()
"""
        running = replace(
            plan,
            portal_argv=(sys.executable, "-IB", "-c", portal),
            desktop_argv=(sys.executable, "-IB", "-c", desktop, str(directory)),
            health_timeout=2.0,
            shutdown_timeout=1.0,
        )
        lock_path = self.profile_dir / ".enrollment.lock"
        lock_path.touch(mode=0o600)
        with lock_path.open("rb") as locked, redirect_stderr(StringIO()) as error:
            fcntl.flock(locked, fcntl.LOCK_EX)
            self.assertEqual(supervise(running), 1)
            self.assertIn("cannot start automatic local enrollment", error.getvalue())
        self.assertEqual((directory / "request.json").read_text(), "interrupted request")
        self.assertEqual(supervise(running), 0)
        self.assertEqual(
            {item.name for item in directory.iterdir()}, {"package.json", "desktop_enroll.js", ".DS_Store"},
        )
        self.assertEqual((directory / "desktop_enroll.js").read_bytes(), original_script)

    def test_darwin_managed_profile_requires_pinned_workbench(self):
        (self.bundle / MANAGED_WORKBENCH).write_bytes(b"unverified workbench")
        with self.assertRaisesRegex(ValueError, "requires the pinned macOS workbench"):
            prepare_darwin_app(self.bundle, self.profile_dir, managed=True)
        self.assertFalse(self.profile_dir.exists())

    def test_darwin_auto_enrollment_requires_unmodified_prepared_helper(self):
        prepare_darwin_app(self.bundle, self.profile_dir, managed=True)
        directory = self.profile_dir / "extensions" / ENROLLMENT_EXTENSION
        path = directory / "desktop_enroll.js"
        path.write_text("different profile extension")
        with mock.patch("desktop_launch._darwin_auto_enrollment", return_value=True):
            with self.assertRaisesRegex(ValueError, "does not match the prepared profile"):
                build_launch_plan(
                    launch_path=self.profile_dir / "launch.json",
                    gateway_url_raw=GATEWAY_URL,
                    gateway_key=GATEWAY_KEY,
                    client_key=CLIENT_KEY,
                    portal_path=self.portal,
                    caller_env=self.caller_env,
                    platform="darwin",
                )

    def test_darwin_explicit_code_stays_manual_on_pinned_bundle(self):
        prepare_darwin_app(self.bundle, self.profile_dir)
        for inmemory in (False, True):
            with self.subTest(inmemory=inmemory), mock.patch(
                "desktop_launch._darwin_auto_enrollment", return_value=True,
            ):
                plan = build_launch_plan(
                    launch_path=self.profile_dir / "launch.json",
                    gateway_url_raw=GATEWAY_URL,
                    gateway_key=GATEWAY_KEY,
                    client_key=CLIENT_KEY,
                    login_code=LOGIN_CODE,
                    portal_path=self.portal,
                    caller_env=self.caller_env,
                    platform="darwin",
                    inmemory_secretstorage=inmemory,
                )
                self.assertIsNone(plan.prepared.enrollment_dir)
                self.assertIn("--web-listen", plan.portal_argv)
                self.assertEqual(plan.portal_env["MAGPIE_DEVIN_DESKTOP_LOGIN_CODE"], LOGIN_CODE)

    def test_darwin_persistent_profile_rejects_os_home_overlap(self):
        global_profile = self.login_home / ".devin"
        prepare_darwin_app(self.bundle, global_profile)
        with self.assertRaisesRegex(ValueError, "overlap a global Devin or Codeium profile"):
            build_launch_plan(
                launch_path=global_profile / "launch.json",
                gateway_url_raw=GATEWAY_URL,
                gateway_key=GATEWAY_KEY,
                client_key=CLIENT_KEY,
                login_code=LOGIN_CODE,
                portal_path=self.portal,
                caller_env=self.caller_env,
                platform="darwin",
            )

    def test_darwin_persistent_rejects_elevated_uid(self):
        prepare_darwin_app(self.bundle, self.profile_dir)
        with mock.patch("os.getuid", return_value=501), mock.patch("os.geteuid", return_value=0):
            with self.assertRaisesRegex(ValueError, "regular login user without elevated privileges"):
                build_launch_plan(
                    launch_path=self.profile_dir / "launch.json",
                    gateway_url_raw=GATEWAY_URL,
                    gateway_key=GATEWAY_KEY,
                    client_key=CLIENT_KEY,
                    login_code=LOGIN_CODE,
                    portal_path=self.portal,
                    caller_env=self.caller_env,
                    platform="darwin",
                )

    def test_darwin_smoke_flags_are_opt_in_and_strictly_bounded(self):
        prepare_darwin_app(self.bundle, self.profile_dir)
        launch_path = self.profile_dir / "launch.json"

        # One-shot in-memory secret storage requires a login code.
        with self.assertRaisesRegex(ValueError, "requires MAGPIE_DEVIN_DESKTOP_LOGIN_CODE"):
            build_launch_plan(
                launch_path=launch_path,
                gateway_url_raw=GATEWAY_URL,
                gateway_key=GATEWAY_KEY,
                client_key=CLIENT_KEY,
                login_code="",
                portal_path=self.portal,
                inmemory_secretstorage=True,
                caller_env=self.caller_env,
                platform="darwin",
            )

        # Valid one-shot smoke with explicit --inmemory-secretstorage and loopback --deny-proxy.
        smoke_plan = build_launch_plan(
            launch_path=launch_path,
            gateway_url_raw=GATEWAY_URL,
            gateway_key=GATEWAY_KEY,
            client_key=CLIENT_KEY,
            login_code=LOGIN_CODE,
            portal_path=self.portal,
            inmemory_secretstorage=True,
            deny_proxy_raw="127.0.0.1:41999",
            caller_env=self.caller_env,
            platform="darwin",
        )
        self.assertEqual(smoke_plan.desktop_env["HOME"], str(self.profile_dir / "home"))
        self.assertIn("--use-inmemory-secretstorage", smoke_plan.desktop_argv)
        self.assertIn("--proxy-server=http://127.0.0.1:41999", smoke_plan.desktop_argv)
        self.assertIn("--proxy-bypass-list=127.0.0.1;localhost;[::1]", smoke_plan.desktop_argv)
        self.assertNotIn("--no-proxy-server", smoke_plan.desktop_argv)
        self.assertEqual(smoke_plan.desktop_env["HTTP_PROXY"], "http://127.0.0.1:41999")
        self.assertEqual(smoke_plan.desktop_env["HTTPS_PROXY"], "http://127.0.0.1:41999")
        self.assertEqual(smoke_plan.desktop_env["http_proxy"], "http://127.0.0.1:41999")
        self.assertEqual(smoke_plan.desktop_env["https_proxy"], "http://127.0.0.1:41999")
        self.assertEqual(smoke_plan.desktop_env["NO_PROXY"], "localhost,127.0.0.1,::1")
        self.assertEqual(smoke_plan.desktop_env["no_proxy"], "localhost,127.0.0.1,::1")

        # Reject non-loopback deny-proxy and colliding port.
        with self.assertRaisesRegex(ValueError, "loopback address"):
            build_launch_plan(
                launch_path=launch_path,
                gateway_url_raw=GATEWAY_URL,
                gateway_key=GATEWAY_KEY,
                client_key=CLIENT_KEY,
                login_code=LOGIN_CODE,
                portal_path=self.portal,
                deny_proxy_raw="10.0.0.5:8080",
                caller_env=self.caller_env,
                platform="darwin",
            )
        with self.assertRaisesRegex(ValueError, "distinct from portal and gateway"):
            build_launch_plan(
                launch_path=launch_path,
                gateway_url_raw=GATEWAY_URL,
                gateway_key=GATEWAY_KEY,
                client_key=CLIENT_KEY,
                login_code=LOGIN_CODE,
                portal_path=self.portal,
                deny_proxy_raw="127.0.0.1:50001",
                caller_env=self.caller_env,
                platform="darwin",
            )
        # Reject --bwrap on Darwin.
        with self.assertRaisesRegex(ValueError, "supported only on Linux"):
            build_launch_plan(
                launch_path=launch_path,
                gateway_url_raw=GATEWAY_URL,
                gateway_key=GATEWAY_KEY,
                client_key=CLIENT_KEY,
                portal_path=self.portal,
                bwrap_path=self.portal,
                caller_env=self.caller_env,
                platform="darwin",
            )

    def test_darwin_stale_bundle_profile_and_config_are_rejected(self):
        prepare_darwin_app(self.bundle, self.profile_dir)
        launch_path = self.profile_dir / "launch.json"
        api = LoopbackEndpoint("127.0.0.1", 50001, "127.0.0.1:50001")
        web = LoopbackEndpoint("127.0.0.1", 3001, "127.0.0.1:3001")
        self.assertEqual(validate_darwin_launch_manifest(launch_path, api, web).platform, "darwin")

        # 1. Stale bundle after app upgrade (version/commit drift).
        product_path = self.bundle / "Contents/Resources/app/product.json"
        orig_product = product_path.read_text(encoding="utf-8")
        product_path.write_text(orig_product.replace("3.15.14", "3.15.15"), encoding="utf-8")
        with self.assertRaisesRegex(ValueError, "stale.*version or commit"):
            validate_darwin_launch_manifest(launch_path, api, web)
        product_path.write_text(orig_product, encoding="utf-8")

        # 2. Tampered bootstrap-fork.js (digest drift / patched NLS guard).
        bootstrap_path = self.bundle / "Contents/Resources/app/out/bootstrap-fork.js"
        orig_bootstrap = bootstrap_path.read_bytes()
        bootstrap_path.write_bytes(orig_bootstrap + b"/*drift*/")
        with self.assertRaisesRegex(ValueError, "stale.*bootstrap-fork.js"):
            validate_darwin_launch_manifest(launch_path, api, web)
        bootstrap_path.write_bytes(orig_bootstrap)

        # 3. Stale/corrupted state.vscdb missing devin-cloud disable marker.
        state_path = self.profile_dir / "profile/User/globalStorage/state.vscdb"
        with closing(sqlite3.connect(state_path)) as db, db:
            db.execute("DELETE FROM ItemTable")
        with self.assertRaisesRegex(ValueError, "migration marker"):
            validate_darwin_launch_manifest(launch_path, api, web)
        with closing(sqlite3.connect(state_path)) as db, db:
            db.execute("INSERT INTO ItemTable (key, value) VALUES (?, ?)",
                       ("devin.acp.devinCloudForceEnableMigrationComplete", "true"))

        # 4. Stale settings.json: remoteHosts or devin-cloud re-enabled, or port drift, or http.proxy.
        settings_path = self.profile_dir / "profile/User/settings.json"
        orig_settings = settings_path.read_text(encoding="utf-8")
        for label, mutator, pattern in (
            ("remoteHosts", lambda d: d.update({"devin.acp.remoteHosts.enabled": True}), "remoteHosts.enabled"),
            ("devin-cloud", lambda d: d["devin.acp.enabledAgents"].update({"devin-cloud": True}), "devin-cloud"),
            ("port-drift", lambda d: d.update({"codeium.apiServerUrl": "http://localhost:59999"}), "does not match"),
            ("http-proxy", lambda d: d.update({"http.proxy": "http://127.0.0.1:8080"}), "http.proxy"),
        ):
            with self.subTest(stale_setting=label):
                data = json.loads(orig_settings)
                mutator(data)
                settings_path.write_text(json.dumps(data), encoding="utf-8")
                with self.assertRaisesRegex(ValueError, pattern):
                    validate_darwin_launch_manifest(launch_path, api, web)
                settings_path.write_text(orig_settings, encoding="utf-8")

        # 5. Tampered inert extension descriptor.
        extra_js = self.profile_dir / "extensions" / LOCAL_SETTINGS_EXTENSION_FOLDER / "evil.js"
        extra_js.write_text("console.log('bad')", encoding="utf-8")
        with self.assertRaisesRegex(ValueError, "pinned inert descriptor"):
            validate_darwin_launch_manifest(launch_path, api, web)
        extra_js.unlink()

        # 6. Stale launcher.json with wrong permissions or unknown field.
        cfg_dir = self.caller_home / ".config/devin-desktop-magpie"
        cfg_dir.mkdir(parents=True)
        cfg_file = cfg_dir / "launcher.json"
        cfg_file.write_text(json.dumps({
            "launch": str(launch_path),
            "gatewayKey": GATEWAY_KEY,
            "clientKey": CLIENT_KEY,
            "staleField": True,
        }), encoding="utf-8")
        cfg_file.chmod(0o600)
        with self.assertRaisesRegex(ValueError, "unsupported field"):
            build_launch_plan(
                gateway_url_raw=GATEWAY_URL,
                portal_path=self.portal,
                caller_env=self.caller_env,
                platform="darwin",
            )
        cfg_file.write_text(json.dumps({
            "launch": str(launch_path),
            "gatewayKey": GATEWAY_KEY,
            "clientKey": CLIENT_KEY,
        }), encoding="utf-8")
        cfg_file.chmod(0o644)
        with self.assertRaisesRegex(ValueError, "mode 0600"):
            build_launch_plan(
                gateway_url_raw=GATEWAY_URL,
                portal_path=self.portal,
                caller_env=self.caller_env,
                platform="darwin",
            )
        cfg_file.chmod(0o600)
        # Valid launcher.json resolves cleanly on relaunch with zero env secrets needed.
        from_cfg = build_launch_plan(
            gateway_url_raw=GATEWAY_URL,
            portal_path=self.portal,
            caller_env={"HOME": str(self.caller_home), "PATH": "/usr/bin:/bin"},
            platform="darwin",
        )
        self.assertEqual(from_cfg.prepared.platform, "darwin")

        # 7. Forbidden override args rejected.
        for bad_arg in (
            "--use-inmemory-secretstorage",
            "--force-disable-user-env",
            "--shared-data-dir=/tmp/other",
            "--crash-reporter-directory=/tmp/other",
            "--no-proxy-server",
            "--proxy-server=http://127.0.0.1:9999",
        ):
            with self.assertRaisesRegex(ValueError, "cannot override"):
                validate_extra_desktop_args([bad_arg])

        # 8. Reject prepared profile overlapping global Devin/Codeium directories.
        global_devin = self.caller_home / ".devin" / "p"
        global_devin.parent.mkdir(parents=True)
        prepare_darwin_app(self.bundle, global_devin)
        with self.assertRaisesRegex(ValueError, "must not overlap a global Devin or Codeium profile"):
            validate_darwin_launch_manifest(
                global_devin / "launch.json", api, web, caller_home=str(self.caller_home)
            )

    def test_cross_platform_rejection_and_linux_parity(self):
        prepare_darwin_app(self.bundle, self.profile_dir)
        darwin_launch = self.profile_dir / "launch.json"
        linux_launch = make_linux_prepared_profile(self.root)
        bwrap = make_stub_executable(self.root / "bwrap")
        api = LoopbackEndpoint("127.0.0.1", 50001, "127.0.0.1:50001")
        web = LoopbackEndpoint("127.0.0.1", 3001, "127.0.0.1:3001")

        # Darwin manifest rejected on Linux, Linux manifest rejected on Darwin.
        with self.assertRaisesRegex(ValueError, "prepare_desktop.py --deb"):
            validate_launch_manifest(darwin_launch, api, web)
        with self.assertRaisesRegex(ValueError, "prepare_desktop.py --app"):
            validate_darwin_launch_manifest(linux_launch, api, web)

        # Darwin smoke flags rejected on Linux.
        with self.assertRaisesRegex(ValueError, "supported only on macOS"):
            build_launch_plan(
                launch_path=linux_launch,
                gateway_url_raw=GATEWAY_URL,
                gateway_key=GATEWAY_KEY,
                client_key=CLIENT_KEY,
                login_code=LOGIN_CODE,
                portal_path=self.portal,
                bwrap_path=bwrap,
                inmemory_secretstorage=True,
                caller_env={"HOME": str(self.caller_home)},
                platform="linux",
            )
        with self.assertRaisesRegex(ValueError, "supported only on macOS"):
            build_launch_plan(
                launch_path=linux_launch,
                gateway_url_raw=GATEWAY_URL,
                gateway_key=GATEWAY_KEY,
                client_key=CLIENT_KEY,
                portal_path=self.portal,
                bwrap_path=bwrap,
                deny_proxy_raw="127.0.0.1:41999",
                caller_env={"HOME": str(self.caller_home)},
                platform="linux",
            )

        # Full Linux plan parity: bwrap command + compat flags + unmodified manifest schema.
        x11_dir = self.root / "x11"
        x11_dir.mkdir()
        import socket
        sock_path = x11_dir / "X0"
        with socket.socket(socket.AF_UNIX, socket.SOCK_STREAM) as srv:
            srv.bind(str(sock_path))
            linux_plan = build_launch_plan(
                launch_path=linux_launch,
                gateway_url_raw=GATEWAY_URL,
                gateway_key=GATEWAY_KEY,
                client_key=CLIENT_KEY,
                login_code=LOGIN_CODE,
                portal_path=self.portal,
                bwrap_path=bwrap,
                caller_env={"HOME": str(self.caller_home), "DISPLAY": ":0"},
                platform="linux",
                x11_socket_dir=x11_dir,
                root_fs=self.root,
            )
        self.assertEqual(linux_plan.bwrap_path, bwrap)
        self.assertEqual(linux_plan.desktop_argv[0], str(bwrap))
        self.assertIn("/published/devin-desktop", linux_plan.desktop_argv)
        self.assertIn("--password-store=basic", linux_plan.desktop_argv)
        self.assertNotIn("--force-disable-user-env", linux_plan.desktop_argv)
        self.assertNotIn("--use-inmemory-secretstorage", linux_plan.desktop_argv)
