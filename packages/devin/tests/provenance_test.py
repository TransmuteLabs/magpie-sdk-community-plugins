from contextlib import closing, redirect_stdout
import hashlib
import io
import json
from pathlib import Path
import runpy
import re
import shutil
import sqlite3
import stat
import struct
import sys
import tarfile
import tempfile
import unittest
import subprocess
from unittest import mock

PACKAGE = Path(__file__).resolve().parents[1]
sys.path.insert(0, str(PACKAGE / "scripts"))

import build as build_module
from build import build
from desktop_launch import LoopbackEndpoint, validate_extra_desktop_args, validate_launch_manifest
from prepare_desktop import GUARD, RESTORED, prepare, prepare_package
from provenance import source_lock, check_tracked_inputs


def assert_same_directory(case, actual, expected):
    actual = Path(actual).resolve(strict=True)
    expected = Path(expected).resolve(strict=True)
    case.assertTrue(actual.is_dir(), f"Not a directory: {actual}")
    case.assertTrue(expected.is_dir(), f"Not a directory: {expected}")
    case.assertTrue(actual.samefile(expected), f"{actual} is not the selected directory {expected}")


class DirectoryIdentityTests(unittest.TestCase):
    def test_existing_wrong_directory_with_same_name_is_refused(self):
        with tempfile.TemporaryDirectory(prefix="devin-wrong-directory-") as temporary:
            selected = Path(temporary) / "selected" / "sdk"
            foreign = Path(temporary) / "foreign" / "sdk"
            selected.mkdir(parents=True)
            foreign.mkdir(parents=True)
            for actual, expected in ((selected, foreign), (foreign, selected)):
                with self.subTest(actual=actual, expected=expected), self.assertRaises(AssertionError):
                    assert_same_directory(self, actual, expected)

    def test_files_and_missing_directories_are_refused(self):
        with tempfile.TemporaryDirectory(prefix="devin-invalid-directory-") as temporary:
            regular = Path(temporary) / "regular"
            regular.write_text("fixture")
            with self.assertRaises(AssertionError):
                assert_same_directory(self, regular, regular)
            missing = Path(temporary) / "missing"
            with self.assertRaises(FileNotFoundError):
                assert_same_directory(self, missing, missing)


class SourceLockTests(unittest.TestCase):
    def test_donor044_records_exact_sources_and_bounded_port(self):
        lock = source_lock(self.source)
        donor = next(item for item in lock["sources"] if item["id"] == "community-devin")
        self.assertEqual(donor["commit"], "b35d4b35b2446bd929896ddeb58f3cb299e9e2d1")
        self.assertEqual(donor["version"], "packages/devin 0.1.44")
        self.assertEqual(next(item["sha256"] for item in donor["artifacts"]
                              if item["path"] == "packages/devin/index.mjs"),
                         "ef90d9e1d117a1015e52ed8417af0ef6b918c8f4d1ffa2a4983225eac38ed059")
        comparison = lock["limits"]["donor044Comparison"]
        self.assertEqual(comparison["referenceBaseline"], "ed84daf06cb9eb961a0d6cd7703e39b7b7f90654")
        self.assertEqual(comparison["referenceRequested"], "fe0a9481cdce045597b04f57d5489aab4d7b21a9")
        self.assertEqual(comparison["referenceObserved"], "1729055bb5c566903ce2adbcf97a7e1b78bd3dc1")
        self.assertTrue(comparison["reportedDirtyNowCommitted"])
        self.assertEqual(comparison["trackedDirtyAtCapture"], [])
        self.assertIn("adapter-owned unsigned retry after invalid_argument", comparison["excluded"])
        self.assertIn("turning a byte-size estimate into known context exhaustion", comparison["excluded"])

    def setUp(self):
        self.home = tempfile.TemporaryDirectory(prefix="devin-provenance-")
        self.source = Path(self.home.name)
        repository = PACKAGE
        for name in ("docs/source-lock.json", "docs/SOURCES.md", "src/magpie-plugin.json",
                     "src/magpie-inbound.json", "src/magpie-agent.json", "src/stock-cli-profile.json", "scripts/build.py",
                     "scripts/provenance.py", "tests/provenance_test.py"):
            target = self.source / name
            target.parent.mkdir(parents=True, exist_ok=True)
            shutil.copyfile(repository / name, target)
        lock = json.loads((repository / "docs/source-lock.json").read_text())
        for watch in lock["watch"]:
            for name in watch["tests"]:
                target = self.source / name
                target.parent.mkdir(parents=True, exist_ok=True)
                shutil.copyfile(repository / name, target)
        self.addCleanup(self.home.cleanup)

    def update(self, change):
        path = self.source / "docs/source-lock.json"
        value = json.loads(path.read_text())
        change(value)
        path.write_text(json.dumps(value))

    def test_every_variant_has_its_exact_packaged_identity(self):
        for name in ("magpie-plugin.json", "magpie-inbound.json", "magpie-agent.json"):
            with self.subTest(name=name):
                lock = source_lock(self.source, name)
                manifest = json.loads((self.source / "src" / name).read_text())
                self.assertEqual(lock["plugin"]["version"], manifest["version"])
                self.assertEqual(lock["plugin"]["sdkMinimum"],
                    str(manifest["contract"]["version"]["major"]) + "." + str(manifest["contract"]["version"]["minor"]))
                self.assertEqual(lock["plugin"]["nativeABI"], manifest["compatibility"]["nativeABI"])
                self.assertEqual(lock["plugin"]["capabilities"], manifest["contract"]["capabilities"])

    def test_request_policy_requires_api12_even_when_manifest_and_lock_agree(self):
        for name in ("magpie-agent.json", "magpie-plugin.json", "magpie-inbound.json"):
            with self.subTest(manifest=name):
                self.setUp()
                path = self.source / "src" / name
                manifest = json.loads(path.read_text())
                manifest["contract"]["version"]["minor"] = 11
                manifest["compatibility"]["hostAPI"] = "^1.11"
                if "request-policy" not in manifest["contract"]["capabilities"]:
                    manifest["contract"]["capabilities"].append("request-policy")
                path.write_text(json.dumps(manifest))

                def downgrade(lock):
                    for variant in lock["limits"]["variants"]:
                        if variant["manifest"] == "src/" + name:
                            variant.update(sdkMinimum="1.11", capabilities=manifest["contract"]["capabilities"])
                    if name == "magpie-agent.json":
                        lock["plugin"]["sdkMinimum"] = "1.11"

                self.update(downgrade)
                with self.assertRaisesRegex(ValueError, "request-policy.*1.12"):
                    source_lock(self.source, name)

    def test_variant_capability_drift_is_refused(self):
        self.update(lambda value: value["limits"]["variants"][0].update(capabilities=["inbound-codec"]))
        with self.assertRaises(ValueError):
            source_lock(self.source)

    def test_manifest_host_api_cannot_understate_its_sdk_floor(self):
        path = self.source / "src/magpie-plugin.json"
        manifest = json.loads(path.read_text())
        manifest["compatibility"]["hostAPI"] = "^1.11"
        path.write_text(json.dumps(manifest))
        with self.assertRaisesRegex(ValueError, "host API"):
            source_lock(self.source)

    def test_stale_module_or_variant_version_is_refused(self):
        self.update(lambda value: value["plugin"].update(version="0.0.0"))
        with self.assertRaises(ValueError):
            source_lock(self.source)
        self.setUp()
        self.update(lambda value: value["limits"]["variants"][2].update(sdkMinimum="1.5"))
        with self.assertRaises(ValueError):
            source_lock(self.source)

    def test_branch_names_and_missing_required_regressions_are_refused(self):
        self.update(lambda value: value["sources"][0].update(commit="main"))
        with self.assertRaises(ValueError):
            source_lock(self.source)
        self.setUp()
        (self.source / "src/agent_account_test.go").unlink()
        with self.assertRaises(ValueError):
            source_lock(self.source)

    def test_source_guide_is_a_required_packaged_input(self):
        (self.source / "docs/SOURCES.md").unlink()
        with self.assertRaises(ValueError):
            source_lock(self.source)

    def test_required_provenance_regressions_must_be_tracked(self):
        # Exercise only Git's read API: no repository/index mutation in tests.
        with mock.patch("subprocess.run", return_value=subprocess.CompletedProcess([], 0)) as git:
            required = check_tracked_inputs(self.source)
        self.assertTrue({"docs/source-lock.json", "docs/SOURCES.md", "scripts/build.py",
                         "scripts/provenance.py", "tests/provenance_test.py",
                         "src/magpie-agent.json", "src/agent_account_test.go"}.issubset(required))
        self.assertEqual(git.call_args.args[0],
                         ["git", "ls-files", "--error-unmatch", "--", *required])
        self.assertEqual(git.call_args.kwargs["cwd"], self.source)
        with mock.patch("subprocess.run", return_value=subprocess.CompletedProcess([], 1)):
            with self.assertRaises(ValueError):
                check_tracked_inputs(self.source)

    def test_genuine_gemini_fixture_is_locked_with_its_oracle_regressions(self):
        lock = source_lock(self.source)
        donor = next(item for item in lock["sources"] if item["id"] == "community-gemini-041")
        self.assertEqual(donor["commit"], "191d94bf6ed95ccc4bc62d77e1dd9201a17f5918")
        fixture = self.source / "src/testdata/gemini-tool-reply.bin"
        digest = hashlib.sha256(fixture.read_bytes()).hexdigest()
        self.assertEqual(digest, "e4ff6e3b5134fe64f3d9761a98d3ddd1af0945ea6f7946fdfe01a9389ebd4162")
        recorded = next(item for item in donor["artifacts"] if item["path"].endswith("gemini-tool-reply.bin"))
        self.assertEqual(recorded["sha256"], digest)
        watch = next(item for item in lock["watch"] if item["source"] == donor["id"])
        self.assertTrue({"src/provider_gemini_test.go", "src/codec/gemini_thought_test.go", "tests/gemini_host_e2e.py"}.issubset(watch["tests"]))


class LayoutTests(unittest.TestCase):
    def test_current_entry_and_reference_links_resolve(self):
        for name in ("README.md", "docs/REFERENCE.md", "docs/PROVIDER-PARITY.md", "docs/CLIPROXY-PROVIDER-CHECK.md"):
            document = PACKAGE / name
            for target in re.findall(r"\]\(([^)]+)\)", document.read_text()):
                if target.startswith(("https:", "http:", "#", "mailto:")):
                    continue
                with self.subTest(document=name, target=target):
                    self.assertTrue((document.parent / target.split("#")[0]).is_file())

    def test_relocated_gemini_oracle_retains_its_hash_and_wire_assertions(self):
        from gemini_host_e2e import oracle
        oracle()


class DesktopProfileTests(unittest.TestCase):
    def setUp(self):
        home = tempfile.TemporaryDirectory(prefix="devin-desktop-prepare-")
        self.addCleanup(home.cleanup)
        root = Path(home.name)
        self.bootstrap = root / "bootstrap-fork.js"
        self.original = b"prefix " + GUARD + b" suffix"
        self.patched = self.original.replace(GUARD, RESTORED)
        self.bootstrap.write_bytes(self.original)
        self.target = root / "separate profile"
        self.pins = {
            "bootstrapForkSHA256": hashlib.sha256(self.original).hexdigest(),
            "developmentProfile": {"bootstrapOverlaySHA256": hashlib.sha256(self.patched).hexdigest()},
        }

    def test_prepare_writes_only_private_local_profile(self):
        prepare(self.bootstrap, self.target, self.pins)
        self.assertEqual(self.bootstrap.read_bytes(), self.original)
        self.assertEqual((self.target / "bootstrap-fork.js").read_bytes(), self.patched)
        self.assertEqual(self.target.stat().st_mode & 0o777, 0o700)
        settings = json.loads((self.target / "profile/User/settings.json").read_text())
        self.assertEqual(settings["codeium.apiServerUrl"], "http://localhost:50001")
        self.assertEqual(settings["devin.acp.enabledAgents"], {"devin-cli": True, "devin-cloud": False})
        launch = json.loads((self.target / "launch.json").read_text())
        self.assertEqual(launch["argv"], [
            f"--user-data-dir={self.target / 'profile'}",
            f"--extensions-dir={self.target / 'extensions'}",
            '--extensionEnvironment={"VSCODE_DEV":"1"}',
        ])
        directories = {
            "HOME": "home",
            "XDG_CONFIG_HOME": "config",
            "XDG_CACHE_HOME": "cache",
            "XDG_DATA_HOME": "data",
            "XDG_STATE_HOME": "state",
            "XDG_RUNTIME_DIR": "runtime",
            "TMPDIR": "tmp",
        }
        self.assertEqual(launch["environment"], {
            name: str(self.target / path) for name, path in directories.items()
        })
        writable = [str(self.target / name) for name in ("profile", "extensions", *directories.values())]
        self.assertEqual(launch["readWriteBinds"], [[path, path] for path in writable])
        for path in map(Path, writable):
            self.assertTrue(path.is_dir() and path.is_relative_to(self.target))
            self.assertEqual(path.stat().st_mode & 0o777, 0o700)
        with self.assertRaises(FileExistsError):
            prepare(self.bootstrap, self.target, self.pins)

    def test_wrong_inputs_leave_no_output(self):
        for value in (b"changed source", GUARD + GUARD):
            with self.subTest(value=value):
                self.bootstrap.write_bytes(value)
                with self.assertRaisesRegex(ValueError, "pinned Desktop"):
                    prepare(self.bootstrap, self.target, self.pins)
                self.assertFalse(self.target.exists())
        self.bootstrap.write_bytes(self.original)
        self.pins["developmentProfile"]["bootstrapOverlaySHA256"] = "0" * 64
        with self.assertRaisesRegex(ValueError, "verified Desktop profile"):
            prepare(self.bootstrap, self.target, self.pins)
        self.assertFalse(self.target.exists())

    def debian_fixture(self, *, traversal=False, conflict=False):
        directory = self.target.parent
        data = directory / "data.tar.xz"
        feature = b"feature"
        binary = b"native-module"
        metadata = json.dumps({"files": {
            "feature.js": {"offset": 0, "size": len(feature),
                           "integrity": {"algorithm": "SHA256", "hash": hashlib.sha256(feature).hexdigest()}},
            "native.node": {"unpacked": True, "size": len(binary), "executable": True},
        }}).encode()
        padded = (len(metadata) + 7) & ~3
        header = struct.pack("<IIII", 4, padded + 4, padded, len(metadata))
        asar = header + metadata + bytes(padded - 4 - len(metadata)) + feature
        prefix = "usr/share/devin-desktop/"
        values = {
            "usr/share/irrelevant": b"not in the profile",
            prefix + "devin-desktop": b"pinned app",
            prefix + "resources/app/out/bootstrap-fork.js": self.original,
            prefix + "resources/app/node_modules/bundled.js": b"bundled dependency",
            prefix + "resources/app/node_modules.asar": asar,
            prefix + "resources/app/node_modules.asar.unpacked/native.node": binary,
        }
        if traversal:
            values[prefix + "../../escape"] = b"out of scope"
        if conflict:
            values[prefix + "resources/app/node_modules/feature.js"] = b"conflicting dependency"
        with tarfile.open(data, "w:xz") as archive:
            for name, payload in values.items():
                member = tarfile.TarInfo("./" + name)
                member.size = len(payload)
                if name == prefix + "devin-desktop":
                    member.mode = 0o755
                archive.addfile(member, io.BytesIO(payload))
        package = directory / "desktop.deb"
        subprocess.run(["ar", "rc", str(package), str(data)], check=True)
        self.pins["debSizeBytes"] = package.stat().st_size
        self.pins["debSHA256"] = hashlib.sha256(package.read_bytes()).hexdigest()
        return package

    def test_prepare_package_exposes_only_private_app_and_exact_dependencies(self):
        package = self.debian_fixture()
        original_package = package.read_bytes()
        prepare_package(package, self.target, self.pins)
        self.assertEqual(package.read_bytes(), original_package)
        self.assertEqual((self.target / "app/resources/app/out/bootstrap-fork.js").read_bytes(), self.original)
        self.assertFalse((self.target / "bootstrap-fork.js").exists())
        self.assertEqual((self.target / "node-modules/feature.js").read_bytes(), b"feature")
        self.assertEqual((self.target / "node-modules/bundled.js").read_bytes(), b"bundled dependency")
        native = self.target / "node-modules/native.node"
        self.assertEqual(native.read_bytes(), b"native-module")
        self.assertTrue(native.stat().st_mode & 0o100)
        self.assertFalse(any(self.target.rglob("irrelevant")))
        launch_path = self.target / "launch.json"
        launch = json.loads(launch_path.read_text())
        self.assertEqual(launch["executable"], "/published/devin-desktop")
        extensions = self.target / "extensions"
        marker = extensions / "codeium.codeium-dev-0.0.1"
        self.assertEqual(launch["argv"], [
            f"--user-data-dir={self.target / 'profile'}",
            f"--extensions-dir={extensions}",
        ])
        self.assertEqual(list(extensions.iterdir()), [marker])
        self.assertEqual(list(marker.iterdir()), [marker / "package.json"])
        storage = self.target / "profile/User/globalStorage/state.vscdb"
        self.assertEqual(storage.stat().st_mode & 0o777, 0o600)
        with closing(sqlite3.connect(storage)) as db:
            self.assertEqual(db.execute("SELECT key, value FROM ItemTable").fetchall(), [
                ("devin.acp.devinCloudForceEnableMigrationComplete", "true"),
            ])
        self.assertEqual(launch["readOnlyBinds"], [
            [str(self.target / "app"), "/published"],
            [str(self.target / "app/resources/app/out/bootstrap-fork.js"),
             "/published/resources/app/out/bootstrap-fork.js"],
            [str(self.target / "node-modules"), "/published/resources/app/node_modules"],
        ])
        api = LoopbackEndpoint("127.0.0.1", 50001, "127.0.0.1:50001")
        web = LoopbackEndpoint("127.0.0.1", 3001, "127.0.0.1:3001")
        planned = validate_launch_manifest(launch_path, api, web)
        self.assertEqual(planned.argv, tuple(launch["argv"]))
        with self.assertRaisesRegex(ValueError, "cannot override"):
            validate_extra_desktop_args(["--extensionDevelopmentPath=/tmp/other"])
        unexpected = marker / "index.js"
        unexpected.write_text("throw new Error('unexpected activation')")
        with self.assertRaisesRegex(ValueError, "pinned inert descriptor"):
            validate_launch_manifest(launch_path, api, web)
        unexpected.unlink()
        legacy = marker.rename(extensions / "codeium.codeium-dev")
        launch["argv"].append(f"--extensionDevelopmentPath={legacy}")
        launch_path.write_text(json.dumps(launch))
        self.assertEqual(validate_launch_manifest(launch_path, api, web).argv,
                         tuple(launch["argv"]))
        with self.assertRaises(FileExistsError):
            prepare_package(package, self.target, self.pins)

    def test_prepare_package_rejects_digest_before_creating_output(self):
        package = self.debian_fixture()
        self.pins["debSHA256"] = "0" * 64
        with self.assertRaisesRegex(ValueError, "pinned Desktop"):
            prepare_package(package, self.target, self.pins)
        self.assertFalse(self.target.exists())

    def test_prepare_package_rejects_paths_outside_app_and_cleans_up(self):
        package = self.debian_fixture(traversal=True)
        with self.assertRaisesRegex(ValueError, "unexpected path"):
            prepare_package(package, self.target, self.pins)
        self.assertFalse(self.target.exists())
        self.assertFalse((self.target.parent / "escape").exists())

    def test_prepare_package_rejects_conflicting_dependency_and_cleans_up(self):
        package = self.debian_fixture(conflict=True)
        with self.assertRaisesRegex(ValueError, "conflicting packaged"):
            prepare_package(package, self.target, self.pins)
        self.assertFalse(self.target.exists())


class DistributionTests(unittest.TestCase):
    def test_distribution_fixture_accepts_same_directory_alias(self):
        with tempfile.TemporaryDirectory(prefix="devin-directory-alias-") as temporary:
            physical = Path(temporary) / "physical"
            physical.mkdir()
            alias = Path(temporary) / "alias"
            alias.symlink_to(physical, target_is_directory=True)
            with mock.patch.object(tempfile, "tempdir", str(alias)):
                self.package()

    def package(self, mode=None, **options):
        repository = PACKAGE
        with tempfile.TemporaryDirectory(prefix="devin-package-") as temporary:
            destination = Path(temporary) / "distribution"
            sdk = Path(temporary) / "selected sdk"
            (sdk / "pkg/extension").mkdir(parents=True)
            (sdk / "pkg/extension/contract.go").write_text("package extension\n")
            (sdk / "sdk/js").mkdir(parents=True)
            for name in ("ui.js", "account-selection.js", "errors.js"):
                (sdk / "sdk/js" / name).write_text("export {};\n")
            before = [(repository / "src" / name).read_bytes() for name in ("go.mod", "go.sum")]
            with mock.patch("subprocess.check_output", return_value=json.dumps({
                "GOOS": "linux", "GOARCH": "amd64", "CGO_ENABLED": "1",
            })), mock.patch("subprocess.run") as compile_native, redirect_stdout(io.StringIO()):
                if mode is None:
                    build(destination, sdk=sdk, **options)
                else:
                    arguments = ["build.py", "--output", str(destination), "--sdk", str(sdk)] + ([mode] if mode else [])
                    with mock.patch.object(sys, "argv", arguments):
                        runpy.run_path(str(repository / "scripts/build.py"), run_name="__main__")
            desktop = mode == "--desktop-development" or options.get("desktop_development", False)
            stock = (mode not in ("--legacy-cli-profile", "--paired-only", "--inbound-only")
                     and options.get("stock_cli_profile") is not False
                     and not options.get("inbound_only") and options.get("agent", True))
            self.assertEqual(compile_native.call_count, 2 if desktop or stock else 1)
            native_call = compile_native.call_args_list[0]
            assert_same_directory(self, native_call.kwargs["cwd"], repository / "src")
            environment = native_call.kwargs["env"]
            assert_same_directory(self, environment["MAGPIE_SDK_SOURCE"], sdk)
            self.assertEqual(environment["GOWORK"], "off")
            self.assertEqual(environment["GOPROXY"], "off")
            self.assertIn("-modfile=", environment["GOFLAGS"])
            self.assertEqual(before, [(repository / "src" / name).read_bytes() for name in ("go.mod", "go.sum")])
            manifest = json.loads((destination / "magpie-plugin.json").read_text())
            lock = json.loads((destination / "source-lock.json").read_text())
            self.assertEqual(lock["plugin"]["version"], manifest["version"])
            self.assertEqual(lock["plugin"]["capabilities"], manifest["contract"]["capabilities"])
            floor = lock["plugin"]["sdkMinimum"]
            version = manifest["contract"]["version"]
            self.assertEqual(floor, str(version["major"]) + "." + str(version["minor"]))
            self.assertEqual(manifest["compatibility"]["hostAPI"], "^" + floor)
            self.assertEqual(manifest["entry"], "plugin.so")
            self.assertEqual(manifest["compatibility"]["platforms"], ["linux/amd64"])
            self.assertNotIn("window", manifest)
            self.assertFalse((destination / "web").exists())
            presentation = json.loads((destination / "package.json").read_text())
            self.assertEqual((presentation["name"], presentation["version"]),
                             (manifest["id"], manifest["version"]))
            self.assertEqual(presentation["magpie"], {"name": "Devin", "icon": "devin"})
            if "providers" in manifest:
                binding, = manifest["authBindings"]
                self.assertEqual((binding["provider"], binding["from"], binding["reauthorize"]),
                                 ("devin", "provider:signin", True))
                self.assertEqual([(method["id"], method["mode"]) for method in binding["methods"]],
                                 [("browser", "poll"), ("api-key", "poll"), ("saved-signin", "poll")])
                self.assertIn("provider-saved-signin", manifest["contract"]["capabilities"])
                saved = binding["methods"][-1]["fields"]
                self.assertEqual([(field["key"], field.get("optional", False)) for field in saved],
                                 [("record", False)])
                self.assertTrue(all(field["type"] == "secret"
                                    for method in binding["methods"] for field in method.get("fields", [])))
            else:
                self.assertNotIn("authBindings", manifest)
            for name in ("SOURCES.md", "ONBOARDING.md", "EXECUTION-FACTS.md", "DONOR-MATRIX.md", "PROVIDER-PARITY.md", "CLIPROXY-PROVIDER-CHECK.md", "DELIVERY-EVIDENCE.md",
                         "CACHE-KEEPALIVE.md", "CACHE-KEEPALIVE-EVIDENCE.md", "GEMINI-SIGNATURE-EVIDENCE.md",
                         "DOMAIN-COMPLETION-EVIDENCE.md"):
                self.assertEqual((destination / name).read_bytes(), (repository / ("docs/history" if name.endswith("-EVIDENCE.md") else "docs") / name).read_bytes())
            if desktop or stock:
                portal_call = compile_native.call_args_list[1]
                self.assertEqual(portal_call.args[0][-3], "-o")
                self.assertEqual(portal_call.args[0][-1], "./cmd/desktop-portal")
                assert_same_directory(self, Path(portal_call.args[0][-2]).parent, destination)
                self.assertEqual(Path(portal_call.args[0][-2]).name, "desktop-portal")
                self.assertEqual(portal_call.kwargs, native_call.kwargs)
            if desktop:
                for name in ("docs/LOCAL-DESKTOP.md", "scripts/prepare_desktop.py",
                             "scripts/desktop_enroll.json", "scripts/desktop_enroll.js"):
                    self.assertEqual((destination / Path(name).name).read_bytes(),
                                     (repository / name).read_bytes())
                supervisor = destination / "devin-desktop-magpie"
                self.assertEqual(supervisor.read_bytes(),
                                 (repository / "scripts/desktop_launch.py").read_bytes())
                self.assertEqual(stat.S_IMODE(supervisor.stat().st_mode), 0o755)
            else:
                self.assertFalse((destination / "prepare_desktop.py").exists())
                self.assertFalse((destination / "desktop_enroll.js").exists())
                self.assertFalse((destination / "desktop_enroll.json").exists())
                self.assertFalse((destination / "devin-desktop-magpie").exists())
            return manifest, lock, native_call.args[0][-1]

    def test_desktop_development_registers_desktop_agent_and_installs_supervisor(self):
        base_manifest, base_lock, base_entry = self.package()
        desktop_manifest, desktop_lock, desktop_entry = self.package("--desktop-development")
        self.assertEqual(base_entry, "./cmd/native-agent")
        self.assertEqual(desktop_entry, "./cmd/native-agent-desktop")
        self.assertEqual(desktop_lock, base_lock)
        desktop_agent = json.loads((PACKAGE / "src/desktop-agent.json").read_text())
        self.assertEqual(desktop_agent, {
            "id": "devin-desktop",
            "name": "Devin Desktop",
            "bin": "devin-desktop-magpie",
            "launch": {
                "executable": "devin-desktop-magpie",
                "managedProfile": True,
                "env": {"MAGPIE_DEVIN_GATEWAY_URL": "{url}"},
            },
        })
        del desktop_agent["launch"]["managedProfile"]
        self.assertEqual(desktop_manifest["agents"], [*base_manifest["agents"], desktop_agent])
        self.assertEqual(
            {key: value for key, value in desktop_manifest.items() if key != "agents"},
            {key: value for key, value in base_manifest.items() if key != "agents"},
        )

    def test_standard_darwin_build_includes_local_desktop_registry(self):
        self.check_darwin_build(legacy=False)

    def test_legacy_darwin_fixture_keeps_packaged_cli_launcher(self):
        self.check_darwin_build(legacy=True)

    def check_darwin_build(self, legacy):
        with tempfile.TemporaryDirectory(prefix="devin-darwin-build-") as temporary:
            root = Path(temporary)
            sdk = root / "sdk"
            (sdk / "pkg/extension").mkdir(parents=True)
            (sdk / "pkg/extension/contract.go").write_text("package extension\n")
            destination = root / "dist-darwin"
            arguments = ["build.py", "--output", str(destination), "--sdk", str(sdk)]
            if legacy:
                arguments.append("--legacy-cli-profile")
            with mock.patch("subprocess.check_output", return_value=json.dumps({
                "GOOS": "darwin", "GOARCH": "arm64", "CGO_ENABLED": "1",
            })), mock.patch("subprocess.run") as compile_native, \
                    mock.patch.object(sys, "argv", arguments):
                runpy.run_path(str(PACKAGE / "scripts/build.py"), run_name="__main__")
            self.assertEqual(compile_native.call_count, 2)
            native_cmd = compile_native.call_args_list[0].args[0]
            portal_cmd = compile_native.call_args_list[1].args[0]
            self.assertEqual(native_cmd[-1], "./cmd/native-agent-desktop")
            self.assertEqual(Path(native_cmd[-2]).name, "plugin.dylib")
            self.assertEqual(portal_cmd[-1], "./cmd/desktop-portal")
            self.assertEqual(Path(portal_cmd[-2]).name, "desktop-portal")
            manifest = json.loads((destination / "magpie-plugin.json").read_text())
            self.assertEqual(manifest["entry"], "plugin.dylib")
            self.assertEqual(manifest["compatibility"]["platforms"], ["darwin/arm64"])
            minor = 25 if legacy else 26
            self.assertEqual(manifest["contract"]["version"]["minor"], minor)
            self.assertEqual(manifest["compatibility"]["hostAPI"], f"^1.{minor}")
            desktop_agent = json.loads((PACKAGE / "src/desktop-registry-agent.json").read_text())
            self.assertIn(desktop_agent, manifest["agents"])
            cli, = (agent for agent in manifest["agents"] if agent["id"] == "devin-native")
            self.assertEqual(cli["name"], "Devin CLI")
            self.assertEqual(cli["profile"], {"target": "devin"})
            self.assertEqual(cli["bin"], "devin")
            if legacy:
                self.assertEqual(cli["launch"]["executable"], "desktop-portal")
                self.assertEqual(cli["launch"]["args"], {"--magpie-mode": "cli"})
                self.assertEqual(cli["launch"]["model"], "--model")
                self.assertNotIn("plain", cli["launch"])
                self.assertNotIn("portal", cli)
            else:
                self.assertNotIn("launch", cli)
                self.assertEqual(cli["portal"]["service"], "devin-cli-portal")
                self.assertEqual(manifest["services"][0]["entry"], "desktop-portal")
                self.assertIn("-ldflags=-X main.stockCLIProfile=enabled", native_cmd)
            supervisor = destination / "devin-desktop-magpie"
            self.assertEqual(supervisor.read_bytes(), (PACKAGE / "scripts/desktop_launch.py").read_bytes())
            self.assertEqual(stat.S_IMODE(supervisor.stat().st_mode), 0o755)
            self.assertEqual(
                (destination / "prepare_desktop.py").read_bytes(),
                (PACKAGE / "scripts/prepare_desktop.py").read_bytes(),
            )

    def test_desktop_development_rejects_unsupported_targets(self):
        with tempfile.TemporaryDirectory(prefix="devin-unsupported-build-") as temporary:
            root = Path(temporary)
            sdk = root / "sdk"
            (sdk / "pkg/extension").mkdir(parents=True)
            (sdk / "pkg/extension/contract.go").write_text("package extension\n")
            for goos, goarch in (("darwin", "amd64"), ("linux", "arm64"), ("windows", "amd64")):
                with self.subTest(target=f"{goos}/{goarch}"):
                    rejected = root / f"dist-{goos}-{goarch}"
                    with mock.patch("subprocess.check_output", return_value=json.dumps({
                        "GOOS": goos, "GOARCH": goarch, "CGO_ENABLED": "1",
                    })), mock.patch("subprocess.run") as no_compile, \
                            self.assertRaisesRegex(SystemExit, "linux/amd64 or darwin/arm64"):
                        build(rejected, sdk=sdk, desktop_development=True)
                    self.assertEqual(no_compile.call_count, 0)
                    self.assertFalse(rejected.exists())

    def test_desktop_development_requires_regular_supervisor_script(self):
        for mode in ("missing", "symlink"):
            with self.subTest(mode=mode), tempfile.TemporaryDirectory(prefix="devin-desktop-supervisor-") as temporary:
                root = Path(temporary)
                workspace = root / "workspace"
                package = workspace / "packages/devin"
                shutil.copytree(PACKAGE / "docs", package / "docs")
                shutil.copytree(PACKAGE / "src", package / "src")
                shutil.copytree(PACKAGE / "tests", package / "tests",
                                ignore=shutil.ignore_patterns("__pycache__"))
                (package / "scripts").mkdir(parents=True)
                for name in ("build.py", "prepare_desktop.py", "provenance.py"):
                    shutil.copyfile(PACKAGE / "scripts" / name, package / "scripts" / name)
                shutil.copyfile(PACKAGE / "package.json", package / "package.json")
                if mode == "symlink":
                    target = root / "outside-script"
                    target.write_text("#!/bin/sh\nexit 0\n")
                    (package / "scripts/desktop_launch.py").symlink_to(target)
                sdk = root / "sdk"
                (sdk / "pkg/extension").mkdir(parents=True)
                (sdk / "pkg/extension/contract.go").write_text("package extension\n")
                destination = root / "distribution"
                with mock.patch.object(build_module, "PACKAGE", package), \
                        mock.patch("subprocess.check_output", return_value=json.dumps({
                            "GOOS": "linux", "GOARCH": "amd64", "CGO_ENABLED": "1",
                        })), mock.patch("subprocess.run") as compile_native, \
                        self.assertRaisesRegex(SystemExit, "scripts/desktop_launch.py"):
                    build(destination, sdk=sdk, desktop_development=True)
                self.assertEqual(compile_native.call_count, 0)
                self.assertFalse(destination.exists())

    def test_default_distribution_contains_all_ready_surfaces(self):
        manifest, lock, entry = self.package()
        package = json.loads((PACKAGE / "package.json").read_text())
        self.assertEqual(manifest["version"], package["version"])
        self.assertEqual(entry, "./cmd/native-agent")
        self.assertEqual(manifest["contract"]["capabilities"], [
            "inbound-codec", "outbound-executor", "account-auth", "model-discovery",
            "usage-reporter", "agent-wiring", "module-rpc", "request-policy",
            "request-inference-transport-handoff", "provider-signin", "provider-saved-signin", "final-retry-settings",
        ])
        self.assertEqual([agent["id"] for agent in manifest["agents"]], ["devin-native"])
        self.assertEqual(manifest["providers"][0]["protocols"], ["chat", "anthropic"])
        desktop = [row for row in manifest["inbounds"] if row["id"] == "devin.desktop-local"]
        self.assertEqual(desktop, [{"id": "devin.desktop-local",
                                    "path": "/magpie.devin_local.DesktopService/GetChatMessage"}])
        self.assertEqual(len(manifest["inbounds"]) - len(desktop), 8)
        self.assertNotIn("accountOperations", manifest)
        self.assertEqual([action["id"] for action in manifest["actions"]],
                         ["devin.cache-keepalive", "devin-cli-portal.configure"])
        self.assertNotIn("launch", manifest["agents"][0])
        self.assertEqual(manifest["agents"][0]["portal"]["service"], "devin-cli-portal")
        self.assertEqual(manifest["services"][0]["entry"], "desktop-portal")
        self.assertEqual(lock["plugin"]["sdkMinimum"], "1.26")
        self.assertEqual([(row["name"], row["default"], row["minimum"], row["maximum"])
                          for row in manifest["settings"]],
                         [("maxSameAccountRetries", -1, -1, 64), ("maxRetryWaitMs", -1, -1, 300000)])
        self.assertEqual(manifest["providers"][0]["accountTasks"],
                         [{"id": "cache-keepalive", "action": "devin.cache-keepalive"}])
        paid = manifest["providers"][0]["options"][0]
        self.assertEqual(paid["key"], "keepAlive")
        self.assertIs(paid["default"], False)
        self.assertIn("paid", paid["confirm"])
        self.assertEqual(source_lock(PACKAGE)["plugin"], lock["plugin"])
        selection = lock["limits"]["standardDistribution"]
        self.assertEqual(selection["manifest"], "src/magpie-agent.json")
        self.assertEqual(selection["entrypoint"], entry)
        self.assertEqual(selection["compatibility"], {
            "--paired-only": "src/magpie-plugin.json", "--inbound-only": "src/magpie-inbound.json",
        })

    def test_legacy_cli_fixture_keeps_pre_portal_contract(self):
        manifest, lock, entry = self.package("--legacy-cli-profile")
        self.assertEqual((manifest["version"], lock["plugin"]["sdkMinimum"], entry),
                         ("0.8.13", "1.16", "./cmd/native-agent"))
        self.assertIn("native-account-operations", manifest["contract"]["capabilities"])
        self.assertEqual(len(manifest["accountOperations"]), 5)
        self.assertEqual(manifest["agents"][0]["launch"]["model"], "--model")
        self.assertNotIn("services", manifest)

    def test_explicit_compatibility_distributions_keep_their_floors(self):
        for options, version, floor, entry, capabilities in [
            ({"agent": False}, "0.5.1", "1.12", "./cmd/native",
             ["inbound-codec", "outbound-executor", "account-auth", "model-discovery", "usage-reporter", "request-policy",
              "provider-signin", "provider-saved-signin"]),
            ({"inbound_only": True}, "0.2.0", "1.1", "./cmd/native-inbound", ["inbound-codec", "model-discovery"]),
        ]:
            with self.subTest(version=version):
                manifest, lock, compiled = self.package(**options)
                self.assertEqual((manifest["version"], lock["plugin"]["sdkMinimum"], compiled),
                                 (version, floor, entry))
                self.assertEqual(manifest["contract"]["capabilities"], capabilities)
                self.assertNotIn("agent-wiring", manifest["contract"]["capabilities"])
                self.assertNotIn("agents", manifest)
                self.assertNotIn("accountOperations", manifest)
                self.assertNotIn("devin.desktop-local", {row["id"] for row in manifest["inbounds"]})
                if version == "0.2.0":
                    self.assertNotIn("providers", manifest)

    def test_cli_defaults_full_with_explicit_compatibility_modes(self):
        default_version = json.loads((PACKAGE / "package.json").read_text())["version"]
        for mode, version, entry in [
            ("", default_version, "./cmd/native-agent"),
            ("--agent", default_version, "./cmd/native-agent"),
            ("--paired-only", "0.5.1", "./cmd/native"),
            ("--inbound-only", "0.2.0", "./cmd/native-inbound"),
        ]:
            with self.subTest(mode=mode):
                manifest, _, compiled = self.package(mode=mode)
                self.assertEqual((manifest["version"], compiled), (version, entry))


if __name__ == "__main__":
    unittest.main()
