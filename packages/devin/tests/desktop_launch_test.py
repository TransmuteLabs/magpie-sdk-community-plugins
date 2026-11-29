"""Check Desktop portal readiness, Darwin profile/launcher invariants, and Linux parity."""

import ast
from contextlib import closing, redirect_stderr
from dataclasses import replace
import fcntl
import hashlib
from http.server import BaseHTTPRequestHandler, HTTPServer
from importlib.machinery import SourceFileLoader
import importlib.util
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
    DARWIN_AUTH_SESSION_KEY,
    DEFAULT_DARWIN_APP,
    ENROLLMENT_EXTENSION,
    LOCAL_SETTINGS_EXTENSION_FOLDER,
    LOCAL_SETTINGS_SHA256,
    MANAGED_PROFILE_ENV,
    LoopbackEndpoint,
    build_launch_plan,
    main as launcher_main,
    prepare_managed_profile,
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


class DarwinManagedProfilePreparerAndOpenTest(unittest.TestCase):
    def setUp(self):
        self._tmp = TemporaryDirectory(dir="/tmp", prefix="mp-mg-")
        self.root = Path(self._tmp.name).resolve()
        self.bundle = make_darwin_bundle(self.root)
        workbench = self.bundle / MANAGED_WORKBENCH
        workbench.parent.mkdir(parents=True)
        workbench.write_bytes(b"managed workbench fixture")
        self.workbench_sha = hashlib.sha256(workbench.read_bytes()).hexdigest()
        self.auth_shas = (
            hashlib.sha256(
                (self.bundle / "Contents/Resources/app/extensions/windsurf-auth/dist/extension.js").read_bytes()
            ).hexdigest(),
            hashlib.sha256(
                (self.bundle / "Contents/Resources/app/extensions/windsurf/dist/extension.js").read_bytes()
            ).hexdigest(),
        )
        self.enterContext(mock.patch("prepare_desktop.MANAGED_WORKBENCH_SHA256", self.workbench_sha))
        self.enterContext(mock.patch("desktop_launch.DARWIN_AUTH_FILES", self.auth_shas))
        self.enterContext(mock.patch("desktop_launch.DEFAULT_DARWIN_APP", self.bundle))

        self.caller_home = self.root / "ch"
        self.caller_home.mkdir()
        self.login_home = self.root / "lh"
        self.login_home.mkdir()
        self.enterContext(mock.patch("pwd.getpwuid", return_value=SimpleNamespace(pw_dir=str(self.login_home))))

        self.managed_root = self.login_home / ".mp-agent-0123456789abcdef"
        self.managed_root.mkdir(mode=0o700)
        self.snapshot_file = self.managed_root / "action-snapshot.json"
        self.snapshot_file.write_text('{"snapshot":"host-only"}\n', encoding="utf-8")
        self.snapshot_file.chmod(0o600)

    def tearDown(self):
        sys.modules.pop("_devin_prepare_desktop", None)
        self._tmp.cleanup()

    def _make_packaged_launcher(self, name: str = "pkg"):
        scripts_dir = Path(__file__).resolve().parents[1] / "scripts"
        pkg_dir = self.root / name
        pkg_dir.mkdir(mode=0o700)
        for filename in ("prepare_desktop.py", "desktop_enroll.json", "desktop_enroll.js"):
            (pkg_dir / filename).write_bytes((scripts_dir / filename).read_bytes())
        entry = pkg_dir / "devin-desktop-magpie"
        entry.write_bytes((scripts_dir / "desktop_launch.py").read_bytes())
        entry.chmod(0o755)
        portal = make_stub_executable(pkg_dir / "desktop-portal")

        loader = SourceFileLoader(f"packaged_devin_launcher_{name}", str(entry))
        spec = importlib.util.spec_from_loader(loader.name, loader)
        self.assertIsNotNone(spec)
        self.assertIsNotNone(spec.loader)
        module = importlib.util.module_from_spec(spec)
        sys.modules[spec.name] = module
        self.addCleanup(sys.modules.pop, spec.name, None)
        spec.loader.exec_module(module)
        prepare_mod = module._load_prepare_desktop()
        self.assertEqual(Path(prepare_mod.__file__).resolve(), (pkg_dir / "prepare_desktop.py").resolve())
        self.enterContext(mock.patch.object(prepare_mod, "MANAGED_WORKBENCH_SHA256", self.workbench_sha))
        self.enterContext(mock.patch.object(module, "DARWIN_AUTH_FILES", self.auth_shas))
        self.enterContext(mock.patch.object(module, "DEFAULT_DARWIN_APP", self.bundle))
        return pkg_dir, entry, portal, module

    def _write_managed_launcher_json(
        self,
        root: Path,
        *,
        launch: str | None = None,
        gateway_key: str = GATEWAY_KEY,
        client_key: str = CLIENT_KEY,
        extra: dict[str, object] | None = None,
        mode: int = 0o600,
    ) -> Path:
        payload: dict[str, object] = {
            "launch": str(root / "desktop" / "launch.json") if launch is None else launch,
            "gatewayKey": gateway_key,
            "clientKey": client_key,
        }
        if extra:
            payload.update(extra)
        cfg = root / "launcher.json"
        cfg.write_text(json.dumps(payload, indent=2) + "\n", encoding="utf-8")
        cfg.chmod(mode)
        return cfg

    def test_managed_preparer_load_leaves_installed_package_unchanged(self):
        with mock.patch.object(sys, "dont_write_bytecode", True):
            package, _, _, launcher = self._make_packaged_launcher("pkg-no-bytecode")
        sys.modules.pop("_devin_prepare_desktop")

        def inventory():
            return {
                path.relative_to(package): path.read_bytes() if path.is_file() else None
                for path in package.rglob("*")
            }

        before = inventory()
        with mock.patch.object(sys, "dont_write_bytecode", False):
            prepare = launcher._load_prepare_desktop()

        self.assertEqual(Path(prepare.__file__), package / "prepare_desktop.py")
        after = inventory()
        self.assertEqual(sorted(str(path) for path in after.keys() - before.keys()), [])
        self.assertEqual(after, before)

    def test_prepare_managed_profile_creates_and_revalidates_preserving_enrolled_history(self):
        _, _, _, packaged = self._make_packaged_launcher("pkg-prep")
        self.assertEqual(DEFAULT_DARWIN_APP, Path("/Applications/Devin.app"))

        with redirect_stderr(StringIO()) as err:
            code = packaged.main(
                ["--prepare-managed-profile", str(self.managed_root)],
                caller_env={"HOME": str(self.caller_home)},
                platform="darwin",
            )
        self.assertEqual(code, 0, err.getvalue())
        self.assertFalse((self.managed_root / "launcher.json").exists())
        self.assertEqual(self.snapshot_file.read_text(encoding="utf-8"), '{"snapshot":"host-only"}\n')

        desktop_dir = self.managed_root / "desktop"
        self.assertEqual(desktop_dir.stat().st_mode & 0o777, 0o700)
        launch_path = desktop_dir / "launch.json"
        manifest = json.loads(launch_path.read_text(encoding="utf-8"))
        self.assertEqual(manifest["platform"], "darwin")
        self.assertEqual(manifest["bundle"]["path"], str(self.bundle))
        for value in manifest["environment"].values():
            self.assertTrue(value.startswith("/"))
            self.assertTrue(Path(value).is_relative_to(desktop_dir))
        self.assertTrue((desktop_dir / "extensions" / ENROLLMENT_EXTENSION / "desktop_enroll.js").is_file())

        # Simulate enrolled session and workspace history; repeated prepare must preserve every byte.
        state_path = desktop_dir / "profile/User/globalStorage/state.vscdb"
        with closing(sqlite3.connect(state_path)) as db, db:
            db.execute(
                "INSERT INTO ItemTable (key, value) VALUES (?, ?)",
                (DARWIN_AUTH_SESSION_KEY, '{"type":"Buffer","data":[9,8,7]}'),
            )
        history_dir = desktop_dir / "profile/User/workspaceStorage/ws-1"
        history_dir.mkdir(parents=True, mode=0o700)
        (history_dir / "history.json").write_text('{"turns":["keep-me"]}\n', encoding="utf-8")
        (desktop_dir / "extensions/extensions.json").write_text("[]\n", encoding="utf-8")
        before = hash_tree(self.managed_root)

        with redirect_stderr(StringIO()) as err:
            again = packaged.main(
                ["--prepare-managed-profile", str(self.managed_root)],
                caller_env={"HOME": str(self.caller_home)},
                platform="darwin",
            )
        self.assertEqual(again, 0, err.getvalue())
        self.assertEqual(hash_tree(self.managed_root), before)

    def test_prepare_managed_profile_refuses_invalid_roots_existing_paths_and_bundles(self):
        with self.assertRaisesRegex(ValueError, "only on macOS"):
            prepare_managed_profile(
                str(self.managed_root),
                app_bundle=self.bundle,
                caller_env={"HOME": str(self.caller_home)},
                platform="linux",
            )

        for bad_argv in (
            ["--prepare-managed-profile", str(self.managed_root), "--gateway", GATEWAY_URL],
            ["--prepare-managed-profile", str(self.managed_root), "--launch", str(self.managed_root / "desktop/launch.json")],
            ["--prepare-managed-profile", str(self.managed_root), "--listen", "127.0.0.1:50001"],
            ["--prepare-managed-profile", str(self.managed_root), "--"],
            ["--prepare-managed-profile", str(self.managed_root), "--", "--extra"],
        ):
            with self.subTest(argv=bad_argv), redirect_stderr(StringIO()) as err:
                rc = launcher_main(
                    bad_argv,
                    caller_env={"HOME": str(self.caller_home)},
                    platform="darwin",
                    darwin_app=self.bundle,
                )
                self.assertEqual(rc, 2)
                self.assertIn("cannot be combined", err.getvalue())

        # Missing, relative, non-canonical, symlink, file, bad mode, wrong uid, and HOME/global overlaps.
        symlink_root = self.root / "sym-root"
        symlink_root.symlink_to(self.managed_root)
        file_root = self.root / "file-root"
        file_root.write_text("not-a-dir", encoding="utf-8")
        wide_root = self.root / "wide-root"
        wide_root.mkdir(mode=0o755)
        wide_root.chmod(0o755)
        global_devin = self.login_home / ".devin"
        global_devin.mkdir(mode=0o700)
        global_lib = self.login_home / "Library"
        global_lib.mkdir(mode=0o700)

        for label, bad_root, pattern in (
            ("missing", str(self.root / "absent"), "must already exist"),
            ("relative", "relative/root", "clean absolute path"),
            ("root-slash", "/", "clean absolute path"),
            ("trailing-slash", str(self.managed_root) + "/", "clean absolute path"),
            ("dotdot", str(self.login_home) + "/../lh/.mp-agent-0123456789abcdef", "clean absolute path"),
            ("symlink", str(symlink_root), "must not be a symlink"),
            ("file", str(file_root), "must be a directory"),
            ("mode-0755", str(wide_root), "mode 0700"),
            ("login-home", str(self.login_home), "separate from caller and login HOME"),
            ("global-devin", str(global_devin), "overlap a global Devin or Codeium profile"),
            ("global-library", str(global_lib), "overlap a global Devin or Codeium profile"),
        ):
            with self.subTest(bad_root=label):
                if label == "login-home":
                    self.login_home.chmod(0o700)
                with self.assertRaisesRegex(ValueError, pattern):
                    prepare_managed_profile(
                        bad_root,
                        app_bundle=self.bundle,
                        caller_env={"HOME": str(self.caller_home)},
                        platform="darwin",
                    )

        with self.assertRaisesRegex(ValueError, "owned by the current user"):
            prepare_managed_profile(
                str(self.managed_root),
                app_bundle=self.bundle,
                caller_env={"HOME": str(self.caller_home)},
                platform="darwin",
                expected_uid=os.geteuid() + 1,
            )

        # Refuse invalid existing <root>/desktop paths without deleting or modifying them.
        valid_external = self.root / "ext-valid"
        prepare_darwin_app(self.bundle, valid_external, managed=True)
        desktop_dir = self.managed_root / "desktop"

        desktop_dir.symlink_to(valid_external)
        with self.assertRaisesRegex(ValueError, "must not be a symlink"):
            prepare_managed_profile(
                str(self.managed_root),
                app_bundle=self.bundle,
                caller_env={"HOME": str(self.caller_home)},
                platform="darwin",
            )
        self.assertTrue(desktop_dir.is_symlink())
        desktop_dir.unlink()

        desktop_dir.write_text("keep-file", encoding="utf-8")
        with self.assertRaisesRegex(ValueError, "must be a directory"):
            prepare_managed_profile(
                str(self.managed_root),
                app_bundle=self.bundle,
                caller_env={"HOME": str(self.caller_home)},
                platform="darwin",
            )
        self.assertEqual(desktop_dir.read_text(encoding="utf-8"), "keep-file")
        desktop_dir.unlink()

        desktop_dir.mkdir(mode=0o700)
        sentinel = desktop_dir / "keep.txt"
        sentinel.write_text("untouched", encoding="utf-8")
        with self.assertRaisesRegex(ValueError, "existing regular file"):
            prepare_managed_profile(
                str(self.managed_root),
                app_bundle=self.bundle,
                caller_env={"HOME": str(self.caller_home)},
                platform="darwin",
            )
        self.assertEqual(sentinel.read_text(encoding="utf-8"), "untouched")
        shutil.rmtree(desktop_dir)

        # Manual non-managed profile at <root>/desktop must be refused, not overwritten.
        prepare_darwin_app(self.bundle, desktop_dir, managed=False)
        manual_before = hash_tree(desktop_dir)
        with self.assertRaisesRegex(ValueError, "--managed"):
            prepare_managed_profile(
                str(self.managed_root),
                app_bundle=self.bundle,
                caller_env={"HOME": str(self.caller_home)},
                platform="darwin",
            )
        self.assertEqual(hash_tree(desktop_dir), manual_before)
        shutil.rmtree(desktop_dir)

        # Valid managed profile whose launch.json has a non-canonical path or wrong bundle must fail.
        prepare_managed_profile(
            str(self.managed_root),
            app_bundle=self.bundle,
            caller_env={"HOME": str(self.caller_home)},
            platform="darwin",
        )
        desktop_dir.chmod(0o755)
        with self.assertRaisesRegex(ValueError, "mode 0700"):
            prepare_managed_profile(
                str(self.managed_root),
                app_bundle=self.bundle,
                caller_env={"HOME": str(self.caller_home)},
                platform="darwin",
            )
        desktop_dir.chmod(0o700)

        launch_path = desktop_dir / "launch.json"
        original_launch = launch_path.read_text(encoding="utf-8")
        bad_manifest = json.loads(original_launch)
        bad_manifest["argv"][0] = f"--user-data-dir={desktop_dir}/profile/../profile"
        launch_path.write_text(json.dumps(bad_manifest), encoding="utf-8")
        with self.assertRaisesRegex(ValueError, "must be an absolute path"):
            prepare_managed_profile(
                str(self.managed_root),
                app_bundle=self.bundle,
                caller_env={"HOME": str(self.caller_home)},
                platform="darwin",
            )
        launch_path.write_text(original_launch, encoding="utf-8")

        other_bundle = make_darwin_bundle(self.root / "other-app")
        other_wb = other_bundle / MANAGED_WORKBENCH
        other_wb.parent.mkdir(parents=True)
        other_wb.write_bytes(b"managed workbench fixture")
        with self.assertRaisesRegex(ValueError, "must use"):
            prepare_managed_profile(
                str(self.managed_root),
                app_bundle=other_bundle,
                caller_env={"HOME": str(self.caller_home)},
                platform="darwin",
            )

        # Unpinned auth extension rejected before creating a new desktop profile.
        fresh_root = self.login_home / ".mp-agent-fedcba9876543210"
        fresh_root.mkdir(mode=0o700)
        with mock.patch("desktop_launch.DARWIN_AUTH_FILES", ("0" * 64, "1" * 64)):
            with self.assertRaisesRegex(ValueError, "pinned macOS Devin auth extensions"):
                prepare_managed_profile(
                    str(fresh_root),
                    app_bundle=self.bundle,
                    caller_env={"HOME": str(self.caller_home)},
                    platform="darwin",
                )
        self.assertFalse((fresh_root / "desktop").exists())

    def test_managed_open_uses_profile_launcher_json_and_blocks_overrides_and_leakage(self):
        pkg_dir, _, pkg_portal, packaged = self._make_packaged_launcher("pkg-open")
        self.assertEqual(
            packaged.main(
                ["--prepare-managed-profile", str(self.managed_root)],
                caller_env={"HOME": str(self.caller_home)},
                platform="darwin",
            ),
            0,
        )
        managed_gw_key = "managed-gw-key-0123456789abcdef0123456789"
        managed_client_key = "managed-cl-key-fedcba9876543210fedcba9876"
        self._write_managed_launcher_json(
            self.managed_root,
            gateway_key=managed_gw_key,
            client_key=managed_client_key,
        )

        # Place competing manual XDG launcher.json and ambient env overrides.
        xdg_dir = self.root / "xdg"
        manual_cfg_dir = xdg_dir / "devin-desktop-magpie"
        manual_cfg_dir.mkdir(parents=True)
        other_profile = self.root / "other-p"
        prepare_darwin_app(self.bundle, other_profile, managed=True)
        manual_cfg = manual_cfg_dir / "launcher.json"
        manual_cfg.write_text(json.dumps({
            "launch": str(other_profile / "launch.json"),
            "gatewayKey": "ambient-xdg-gateway-key-0123456789abcdef",
            "clientKey": "ambient-xdg-client-key-0123456789abcdef",
            "loginCode": LOGIN_CODE,
        }), encoding="utf-8")
        manual_cfg.chmod(0o600)
        decoy_portal = make_stub_executable(self.root / "decoy-portal")

        ambient_env = {
            "HOME": str(self.caller_home),
            "XDG_CONFIG_HOME": str(xdg_dir),
            MANAGED_PROFILE_ENV: str(self.managed_root),
            "MAGPIE_DEVIN_GATEWAY_URL": GATEWAY_URL,
            "MAGPIE_GATEWAY_KEY": "ambient-env-gateway-key-0123456789abcdef",
            "MAGPIE_DEVIN_DESKTOP_KEY": "ambient-env-client-key-0123456789abcdef",
            "MAGPIE_DEVIN_DESKTOP_LOGIN_CODE": LOGIN_CODE,
            "MAGPIE_DEVIN_DESKTOP_LAUNCH": str(other_profile / "launch.json"),
            "MAGPIE_DEVIN_DESKTOP_PORTAL": str(decoy_portal),
            "DEVIN_API_KEY": "ambient-devin-secret",
        }

        # Fresh managed Open via main(): ignores ambient overrides, uses <root>/launcher.json and sibling portal.
        captured: list[object] = []
        with mock.patch.object(packaged, "supervise", side_effect=lambda plan: (captured.append(plan), 0)[1]):
            rc = packaged.main([], caller_env=ambient_env, platform="darwin")
        self.assertEqual(rc, 0)
        self.assertEqual(len(captured), 1)
        first_plan = captured[0]
        self.assertEqual(first_plan.portal_path, pkg_portal.resolve())
        self.assertEqual(first_plan.prepared.base_dir, self.managed_root / "desktop")
        self.assertEqual(first_plan.portal_env["MAGPIE_GATEWAY_KEY"], managed_gw_key)
        self.assertEqual(first_plan.portal_env["MAGPIE_DEVIN_DESKTOP_KEY"], managed_client_key)
        self.assertRegex(first_plan.portal_env["MAGPIE_DEVIN_DESKTOP_LOGIN_CODE"], r"^ott\$[0-9a-f]{64}$")
        self.assertNotEqual(first_plan.portal_env["MAGPIE_DEVIN_DESKTOP_LOGIN_CODE"], LOGIN_CODE)
        self.assertNotIn(MANAGED_PROFILE_ENV, first_plan.portal_env)
        self.assertNotIn("--web-listen", first_plan.portal_argv)
        self.assertEqual(
            first_plan.prepared.enrollment_dir,
            self.managed_root / "desktop/extensions" / ENROLLMENT_EXTENSION,
        )
        for key in first_plan.desktop_env:
            self.assertFalse(key.startswith("MAGPIE_"))
        self.assertNotIn(MANAGED_PROFILE_ENV, first_plan.desktop_env)
        for secret in (
            managed_gw_key,
            managed_client_key,
            first_plan.portal_env["MAGPIE_DEVIN_DESKTOP_LOGIN_CODE"],
            LOGIN_CODE,
            "ambient-env-gateway-key-0123456789abcdef",
            "ambient-env-client-key-0123456789abcdef",
            "ambient-devin-secret",
        ):
            self.assertNotIn(secret, repr(first_plan.desktop_env))
            self.assertNotIn(secret, repr(first_plan.desktop_argv))
            self.assertNotIn(secret, repr(first_plan.portal_argv))
        self.assertEqual(self.snapshot_file.read_text(encoding="utf-8"), '{"snapshot":"host-only"}\n')

        # Enrolled managed relaunch preserves session without ephemeral ott$ or enrollment_dir.
        state_path = self.managed_root / "desktop/profile/User/globalStorage/state.vscdb"
        with closing(sqlite3.connect(state_path)) as db, db:
            db.execute(
                "INSERT INTO ItemTable (key, value) VALUES (?, ?)",
                (DARWIN_AUTH_SESSION_KEY, '{"type":"Buffer","data":[1,2,3]}'),
            )
        relaunch_plan = packaged.build_launch_plan(
            gateway_url_raw=GATEWAY_URL,
            caller_env=ambient_env,
            platform="darwin",
        )
        self.assertIsNone(relaunch_plan.prepared.enrollment_dir)
        self.assertNotIn("MAGPIE_DEVIN_DESKTOP_LOGIN_CODE", relaunch_plan.portal_env)
        self.assertNotIn("--web-listen", relaunch_plan.portal_argv)

        # Explicit CLI and direct secret/path overrides are rejected in managed mode.
        for bad_cli, pattern in (
            (["--launch", str(other_profile / "launch.json")], "--launch cannot be used"),
            (["--gateway", "http://127.0.0.1:3426"], "--gateway cannot be used"),
            (["--portal", str(decoy_portal)], "--portal cannot be used"),
            (["--web-listen", "127.0.0.1:3002"], "--web-listen cannot be used"),
            (["--inmemory-secretstorage"], "--inmemory-secretstorage cannot be used"),
        ):
            with self.subTest(bad_cli=bad_cli), redirect_stderr(StringIO()) as err:
                rc = packaged.main(bad_cli, caller_env=ambient_env, platform="darwin")
                self.assertEqual(rc, 2)
                self.assertIn(pattern, err.getvalue())

        for kwargs in (
            {"gateway_key": GATEWAY_KEY},
            {"client_key": CLIENT_KEY},
            {"login_code": LOGIN_CODE},
        ):
            with self.subTest(secret_override=kwargs):
                with self.assertRaisesRegex(ValueError, "manual secret overrides cannot be used"):
                    packaged.build_launch_plan(
                        gateway_url_raw=GATEWAY_URL,
                        caller_env=ambient_env,
                        platform="darwin",
                        **kwargs,
                    )

        # Empty MAGPIE_AGENT_PROFILE, Linux platform, bad launcher.json, bad launch path, and tampered helper fail closed.
        with self.assertRaisesRegex(ValueError, "clean absolute path"):
            packaged.build_launch_plan(
                gateway_url_raw=GATEWAY_URL,
                caller_env={**ambient_env, MANAGED_PROFILE_ENV: ""},
                platform="darwin",
            )
        with self.assertRaisesRegex(ValueError, "only on macOS"):
            packaged.build_launch_plan(
                gateway_url_raw=GATEWAY_URL,
                caller_env=ambient_env,
                platform="linux",
            )

        cfg_path = self.managed_root / "launcher.json"
        cfg_path.chmod(0o644)
        with self.assertRaisesRegex(ValueError, "mode 0600"):
            packaged.build_launch_plan(gateway_url_raw=GATEWAY_URL, caller_env=ambient_env, platform="darwin")
        cfg_path.chmod(0o600)

        linked_cfg = self.root / "linked-launcher.json"
        os.link(cfg_path, linked_cfg)
        with self.assertRaisesRegex(ValueError, "additional links"):
            packaged.build_launch_plan(gateway_url_raw=GATEWAY_URL, caller_env=ambient_env, platform="darwin")
        linked_cfg.unlink()

        self._write_managed_launcher_json(self.managed_root, extra={"loginCode": LOGIN_CODE})
        with self.assertRaisesRegex(ValueError, "must not contain loginCode"):
            packaged.build_launch_plan(gateway_url_raw=GATEWAY_URL, caller_env=ambient_env, platform="darwin")

        self._write_managed_launcher_json(self.managed_root, launch=str(other_profile / "launch.json"))
        with self.assertRaisesRegex(ValueError, "must point to <root>/desktop/launch.json"):
            packaged.build_launch_plan(gateway_url_raw=GATEWAY_URL, caller_env=ambient_env, platform="darwin")

        cfg_path.unlink()
        with self.assertRaisesRegex(ValueError, "managed launcher config is missing"):
            packaged.build_launch_plan(gateway_url_raw=GATEWAY_URL, caller_env=ambient_env, platform="darwin")

        cfg_path.symlink_to(manual_cfg)
        with self.assertRaisesRegex(ValueError, "must not be a symlink"):
            packaged.build_launch_plan(gateway_url_raw=GATEWAY_URL, caller_env=ambient_env, platform="darwin")
        cfg_path.unlink()
        self._write_managed_launcher_json(
            self.managed_root, gateway_key=managed_gw_key, client_key=managed_client_key,
        )

        # Tampered enrollment helper must still be rejected on enrolled managed Open.
        enroll_js = self.managed_root / "desktop/extensions" / ENROLLMENT_EXTENSION / "desktop_enroll.js"
        original_enroll = enroll_js.read_bytes()
        enroll_js.write_bytes(b"tampered")
        with self.assertRaisesRegex(ValueError, "does not match the prepared profile"):
            packaged.build_launch_plan(gateway_url_raw=GATEWAY_URL, caller_env=ambient_env, platform="darwin")
        enroll_js.write_bytes(original_enroll)

        # Symlinked packaged desktop-portal rejected in managed mode.
        pkg_portal.unlink()
        pkg_portal.symlink_to(decoy_portal)
        with self.assertRaisesRegex(ValueError, "must not be a symlink"):
            packaged.build_launch_plan(gateway_url_raw=GATEWAY_URL, caller_env=ambient_env, platform="darwin")

    def test_manual_flow_preserved_when_managed_profile_env_absent(self):
        manual_dir = self.root / "manual-p"
        prepare_darwin_app(self.bundle, manual_dir, managed=False)
        manual_portal = make_stub_executable(self.root / "manual-portal")
        plan = build_launch_plan(
            launch_path=manual_dir / "launch.json",
            gateway_url_raw=GATEWAY_URL,
            gateway_key=GATEWAY_KEY,
            client_key=CLIENT_KEY,
            login_code=LOGIN_CODE,
            portal_path=manual_portal,
            caller_env={"HOME": str(self.caller_home), "PATH": "/usr/bin:/bin"},
            platform="darwin",
        )
        self.assertEqual(plan.portal_path, manual_portal.resolve())
        self.assertIsNone(plan.prepared.enrollment_dir)
        self.assertIn("--web-listen", plan.portal_argv)
        self.assertEqual(plan.portal_env["MAGPIE_DEVIN_DESKTOP_LOGIN_CODE"], LOGIN_CODE)

    def test_managed_runtime_compatible_with_launchd_python_3_9(self):
        scripts_dir = Path(__file__).resolve().parents[1] / "scripts"
        for filename in ("desktop_launch.py", "prepare_desktop.py"):
            tree = ast.parse((scripts_dir / filename).read_text(encoding="utf-8"), filename=filename)
            for node in ast.walk(tree):
                if isinstance(node, ast.Call):
                    if isinstance(node.func, ast.Attribute) and node.func.attr == "file_digest":
                        self.fail(f"{filename}:{node.lineno} uses Python 3.11+ file_digest")
                    if isinstance(node.func, ast.Name) and node.func.id == "zip":
                        if any(kw.arg == "strict" for kw in node.keywords):
                            self.fail(f"{filename}:{node.lineno} uses Python 3.10+ zip(strict=...)")

        _, _, _, packaged = self._make_packaged_launcher("pkg-py39")
        prepare_mod = packaged._load_prepare_desktop()
        real_zip = zip

        def py39_zip(*iterables, **kwargs):
            if kwargs:
                raise TypeError("zip() takes no keyword arguments")
            return real_zip(*iterables)

        def no_file_digest(*_args, **_kwargs):
            raise AttributeError("module 'hashlib' has no attribute 'file_digest'")

        self._write_managed_launcher_json(self.managed_root)
        ambient_env = {
            "HOME": str(self.caller_home),
            "PATH": "/usr/bin:/bin:/usr/sbin:/sbin",
            MANAGED_PROFILE_ENV: str(self.managed_root),
        }
        with mock.patch.object(packaged, "zip", py39_zip, create=True), \
                mock.patch.object(prepare_mod, "zip", py39_zip, create=True):
            if hasattr(hashlib, "file_digest"):
                ctx = mock.patch.object(hashlib, "file_digest", side_effect=no_file_digest)
            else:
                ctx = mock.MagicMock()
            with ctx:
                for _ in range(2):
                    with redirect_stderr(StringIO()) as err:
                        rc = packaged.main(
                            ["--prepare-managed-profile", str(self.managed_root)],
                            caller_env={"HOME": str(self.caller_home), "PATH": "/usr/bin:/bin:/usr/sbin:/sbin"},
                            platform="darwin",
                        )
                    self.assertEqual(rc, 0, err.getvalue())
                plan = packaged.build_launch_plan(
                    gateway_url_raw=GATEWAY_URL,
                    caller_env=ambient_env,
                    platform="darwin",
                )
                self.assertEqual(plan.prepared.platform, "darwin")

    def test_prepare_managed_profile_publishes_only_after_preparation(self):
        _, _, _, packaged = self._make_packaged_launcher("pkg-devin-prepare")
        prepare = packaged._load_prepare_desktop()
        desktop = self.managed_root / "desktop"
        caller_env = {"HOME": str(self.caller_home)}

        def interrupt_seed(user, *, managed):
            self.assertTrue(managed)
            self.assertTrue((user / "settings.json").is_file())
            self.assertFalse(desktop.exists(), "partially prepared Desktop profile was published")
            raise OSError("fixture interruption")

        with (mock.patch.object(prepare, "_seed_profile_preferences", interrupt_seed),
              self.assertRaisesRegex(ValueError, "fixture interruption")):
            packaged.prepare_managed_profile(
                str(self.managed_root), app_bundle=self.bundle, caller_env=caller_env, platform="darwin",
            )
        self.assertFalse(desktop.exists())
        self.assertEqual(list(self.managed_root.iterdir()), [self.snapshot_file])

        plan = packaged.prepare_managed_profile(
            str(self.managed_root), app_bundle=self.bundle, caller_env=caller_env, platform="darwin",
        )
        self.assertEqual(plan.base_dir, desktop)
        self.assertTrue((desktop / "launch.json").is_file())

    def test_prepare_managed_profile_refreshes_sdk_enrollment_preserving_keys_db_and_history(self):
        pkg_dir, _, _, packaged = self._make_packaged_launcher("pkg-sdk-upgrade")
        with redirect_stderr(StringIO()) as err:
            rc = packaged.main(
                ["--prepare-managed-profile", str(self.managed_root)],
                caller_env={"HOME": str(self.caller_home)},
                platform="darwin",
            )
        self.assertEqual(rc, 0, err.getvalue())

        desktop_dir = self.managed_root / "desktop"
        managed_gw_key = "managed-gw-key-0123456789abcdef0123456789"
        managed_client_key = "managed-cl-key-fedcba9876543210fedcba9876"
        launcher_cfg = self._write_managed_launcher_json(
            self.managed_root, gateway_key=managed_gw_key, client_key=managed_client_key,
        )
        state_path = desktop_dir / "profile/User/globalStorage/state.vscdb"
        with closing(sqlite3.connect(state_path)) as db, db:
            db.execute(
                "INSERT INTO ItemTable (key, value) VALUES (?, ?)",
                (DARWIN_AUTH_SESSION_KEY, '{"type":"Buffer","data":[4,5,6]}'),
            )
            db.execute(
                "INSERT INTO ItemTable (key, value) VALUES (?, ?)",
                ("devin.history.marker", "keep-session-row"),
            )
        history_file = desktop_dir / "profile/User/workspaceStorage/ws-sdk/history.json"
        history_file.parent.mkdir(parents=True, mode=0o700)
        history_file.write_text('{"turns":["sdk-upgrade-keep"]}\n', encoding="utf-8")

        cfg_before = launcher_cfg.read_bytes()
        state_before = state_path.read_bytes()
        history_before = history_file.read_bytes()
        launch_before = (desktop_dir / "launch.json").read_bytes()

        # Simulate SDK upgrade with updated packaged enrollment extension files.
        new_enroll_json = json.dumps({
            "publisher": "magpie",
            "name": "devin-local-enrollment",
            "version": "0.0.2",
            "engines": {"vscode": "^1.0.0"},
            "main": "./desktop_enroll.js",
        }, indent=2) + "\n"
        new_enroll_js = "/* refreshed sdk enrollment helper v2 */\nmodule.exports = { activate() {} };\n"
        (pkg_dir / "desktop_enroll.json").write_text(new_enroll_json, encoding="utf-8")
        (pkg_dir / "desktop_enroll.js").write_text(new_enroll_js, encoding="utf-8")

        ambient_env = {
            "HOME": str(self.caller_home),
            "PATH": "/usr/bin:/bin:/usr/sbin:/sbin",
            MANAGED_PROFILE_ENV: str(self.managed_root),
        }
        # Read-only managed Open must stay fail-closed until prepare refreshes the profile.
        with self.assertRaisesRegex(ValueError, "does not match the prepared profile"):
            packaged.build_launch_plan(gateway_url_raw=GATEWAY_URL, caller_env=ambient_env, platform="darwin")

        # Refuse refresh when helper file has unsafe mode, is a symlink, or enrollment lock is held.
        enroll_dir = desktop_dir / "extensions" / ENROLLMENT_EXTENSION
        enroll_js = enroll_dir / "desktop_enroll.js"
        old_enroll_bytes = enroll_js.read_bytes()
        enroll_js.chmod(0o644)
        with self.assertRaisesRegex(ValueError, "does not match the prepared profile"):
            packaged.prepare_managed_profile(
                str(self.managed_root), app_bundle=self.bundle,
                caller_env={"HOME": str(self.caller_home)}, platform="darwin",
            )
        enroll_js.chmod(0o600)

        decoy_target = self.root / "decoy-enroll.js"
        decoy_target.write_text("decoy", encoding="utf-8")
        enroll_js.unlink()
        enroll_js.symlink_to(decoy_target)
        with self.assertRaisesRegex(ValueError, "does not match the prepared profile"):
            packaged.prepare_managed_profile(
                str(self.managed_root), app_bundle=self.bundle,
                caller_env={"HOME": str(self.caller_home)}, platform="darwin",
            )
        self.assertEqual(decoy_target.read_text(encoding="utf-8"), "decoy")
        enroll_js.unlink()
        enroll_js.write_bytes(old_enroll_bytes)
        enroll_js.chmod(0o600)

        lock_path = desktop_dir / ".enrollment.lock"
        lock_path.touch(mode=0o600)
        with lock_path.open("rb") as lock:
            fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
            with self.assertRaisesRegex(ValueError, "currently enrolling"):
                packaged.prepare_managed_profile(
                    str(self.managed_root), app_bundle=self.bundle,
                    caller_env={"HOME": str(self.caller_home)}, platform="darwin",
                )
        self.assertEqual(enroll_js.read_bytes(), old_enroll_bytes)

        # Profiles created before their first Open may still lack the lock.
        lock_path.unlink()
        refresh_profile = packaged._refresh_existing_managed_profile

        def check_refresh_lock(*args, **kwargs):
            with lock_path.open("rb") as lock:
                with self.assertRaises(BlockingIOError):
                    fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
            return refresh_profile(*args, **kwargs)

        with (mock.patch.object(packaged, "_refresh_existing_managed_profile", check_refresh_lock),
              redirect_stderr(StringIO()) as err):
            rc = packaged.main(
                ["--prepare-managed-profile", str(self.managed_root)],
                caller_env={"HOME": str(self.caller_home)},
                platform="darwin",
            )
        self.assertEqual(rc, 0, err.getvalue())
        self.assertEqual((enroll_dir / "package.json").read_text(encoding="utf-8"), new_enroll_json)
        self.assertEqual(enroll_js.read_text(encoding="utf-8"), new_enroll_js)
        self.assertEqual(enroll_js.stat().st_mode & 0o777, 0o600)
        self.assertEqual(launcher_cfg.read_bytes(), cfg_before)
        self.assertEqual(state_path.read_bytes(), state_before)
        self.assertEqual(history_file.read_bytes(), history_before)
        self.assertEqual((desktop_dir / "launch.json").read_bytes(), launch_before)
        self.assertEqual(self.snapshot_file.read_text(encoding="utf-8"), '{"snapshot":"host-only"}\n')

        plan = packaged.build_launch_plan(gateway_url_raw=GATEWAY_URL, caller_env=ambient_env, platform="darwin")
        self.assertEqual(plan.portal_env["MAGPIE_GATEWAY_KEY"], managed_gw_key)
        self.assertEqual(plan.portal_env["MAGPIE_DEVIN_DESKTOP_KEY"], managed_client_key)
        self.assertIsNone(plan.prepared.enrollment_dir)

    def test_prepare_managed_profile_refreshes_supported_devin_release_preserving_state(self):
        _, _, _, packaged = self._make_packaged_launcher("pkg-devin-upgrade")
        prepare_mod = packaged._load_prepare_desktop()
        with redirect_stderr(StringIO()) as err:
            rc = packaged.main(
                ["--prepare-managed-profile", str(self.managed_root)],
                caller_env={"HOME": str(self.caller_home)},
                platform="darwin",
            )
        self.assertEqual(rc, 0, err.getvalue())

        desktop_dir = self.managed_root / "desktop"
        managed_gw_key = "managed-gw-key-0123456789abcdef0123456789"
        managed_client_key = "managed-cl-key-fedcba9876543210fedcba9876"
        launcher_cfg = self._write_managed_launcher_json(
            self.managed_root, gateway_key=managed_gw_key, client_key=managed_client_key,
        )
        state_path = desktop_dir / "profile/User/globalStorage/state.vscdb"
        with closing(sqlite3.connect(state_path)) as db, db:
            db.execute(
                "INSERT INTO ItemTable (key, value) VALUES (?, ?)",
                (DARWIN_AUTH_SESSION_KEY, '{"type":"Buffer","data":[7,8,9]}'),
            )
        history_file = desktop_dir / "profile/User/workspaceStorage/ws-app/history.json"
        history_file.parent.mkdir(parents=True, mode=0o700)
        history_file.write_text('{"turns":["app-upgrade-keep"]}\n', encoding="utf-8")

        cfg_before = launcher_cfg.read_bytes()
        state_before = state_path.read_bytes()
        history_before = history_file.read_bytes()
        launch_path = desktop_dir / "launch.json"
        old_manifest = json.loads(launch_path.read_text(encoding="utf-8"))

        # Upgrade the pinned app bundle in-place to a new supported Devin release.
        new_version = "3.16.0"
        new_commit = "1" * 40
        new_exec_name = "DevinNext"
        shutil.rmtree(self.bundle)
        make_darwin_bundle(
            self.bundle.parent,
            version=new_version,
            commit=new_commit,
            executable_name=new_exec_name,
            bootstrap_bytes=b"/*v2*/" + GUARD + b"JSON.parse(data)}catch{}}/*v2*/",
        )
        (self.bundle / "Contents/Resources/app/extensions/windsurf-auth/dist/extension.js").write_text(
            "/* auth v2 */", encoding="utf-8",
        )
        (self.bundle / "Contents/Resources/app/extensions/windsurf/dist/extension.js").write_text(
            "/* ext v2 */", encoding="utf-8",
        )
        new_wb = self.bundle / MANAGED_WORKBENCH
        new_wb.parent.mkdir(parents=True)
        new_wb_bytes = b"managed workbench fixture v2"
        new_wb.write_bytes(new_wb_bytes)
        new_wb_sha = hashlib.sha256(new_wb_bytes).hexdigest()
        new_auth_shas = tuple(
            hashlib.sha256((self.bundle / rel).read_bytes()).hexdigest()
            for rel in (
                "Contents/Resources/app/extensions/windsurf-auth/dist/extension.js",
                "Contents/Resources/app/extensions/windsurf/dist/extension.js",
            )
        )

        # Unsupported release must fail closed without touching launch.json or user data.
        with self.assertRaisesRegex(ValueError, "pinned macOS Devin"):
            packaged.prepare_managed_profile(
                str(self.managed_root), app_bundle=self.bundle,
                caller_env={"HOME": str(self.caller_home)}, platform="darwin",
            )
        self.assertEqual(json.loads(launch_path.read_text(encoding="utf-8")), old_manifest)

        ambient_env = {
            "HOME": str(self.caller_home),
            "PATH": "/usr/bin:/bin:/usr/sbin:/sbin",
            MANAGED_PROFILE_ENV: str(self.managed_root),
        }
        with mock.patch.object(prepare_mod, "MANAGED_RELEASE", (new_version, new_commit)), \
                mock.patch.object(prepare_mod, "MANAGED_WORKBENCH_SHA256", new_wb_sha), \
                mock.patch.object(packaged, "DARWIN_AUTH_FILES", new_auth_shas):
            # The old manifest names the previous bundle's executable.
            with self.assertRaisesRegex(ValueError, "CFBundleExecutable"):
                packaged.build_launch_plan(gateway_url_raw=GATEWAY_URL, caller_env=ambient_env, platform="darwin")

            # Tampered executable outside Contents/MacOS must still fail closed.
            tampered = dict(old_manifest)
            tampered["executable"] = "/bin/sh"
            launch_path.write_text(json.dumps(tampered, indent=2) + "\n", encoding="utf-8")
            with self.assertRaisesRegex(ValueError, "CFBundleExecutable"):
                packaged.prepare_managed_profile(
                    str(self.managed_root), app_bundle=self.bundle,
                    caller_env={"HOME": str(self.caller_home)}, platform="darwin",
                )
            launch_path.write_text(json.dumps(old_manifest, indent=2) + "\n", encoding="utf-8")

            with redirect_stderr(StringIO()) as err:
                rc = packaged.main(
                    ["--prepare-managed-profile", str(self.managed_root)],
                    caller_env={"HOME": str(self.caller_home)},
                    platform="darwin",
                )
            self.assertEqual(rc, 0, err.getvalue())
            refreshed = json.loads(launch_path.read_text(encoding="utf-8"))
            self.assertEqual(refreshed["executable"], str(self.bundle / "Contents/MacOS" / new_exec_name))
            self.assertEqual(refreshed["bundle"]["version"], new_version)
            self.assertEqual(refreshed["bundle"]["commit"], new_commit)
            self.assertNotEqual(
                refreshed["bundle"]["bootstrapForkSHA256"],
                old_manifest["bundle"]["bootstrapForkSHA256"],
            )
            self.assertEqual(refreshed["argv"], old_manifest["argv"])
            self.assertEqual(refreshed["environment"], old_manifest["environment"])
            self.assertEqual(launcher_cfg.read_bytes(), cfg_before)
            self.assertEqual(state_path.read_bytes(), state_before)
            self.assertEqual(history_file.read_bytes(), history_before)

            plan = packaged.build_launch_plan(gateway_url_raw=GATEWAY_URL, caller_env=ambient_env, platform="darwin")
            self.assertEqual(plan.prepared.executable, str(self.bundle / "Contents/MacOS" / new_exec_name))
            self.assertEqual(plan.portal_env["MAGPIE_GATEWAY_KEY"], managed_gw_key)
            self.assertEqual(plan.portal_env["MAGPIE_DEVIN_DESKTOP_KEY"], managed_client_key)
            self.assertIsNone(plan.prepared.enrollment_dir)
