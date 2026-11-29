"""Prepare a separate Linux or macOS Desktop profile without changing the application."""

import argparse
from contextlib import closing
import errno
import hashlib
import json
import os
from pathlib import Path, PurePosixPath
import plistlib
import shutil
import sqlite3
import stat
import struct
import subprocess
import tarfile
from tempfile import TemporaryDirectory


GUARD = b"if(!(process.env.VSCODE_DEV||!e)){try{globalThis._VSCODE_NLS_MESSAGES="
RESTORED = b"if(e){try{globalThis._VSCODE_NLS_MESSAGES="
LIMIT = 4 << 20
APP_ROOT = PurePosixPath("usr/share/devin-desktop")
LOCAL_SETTINGS_EXTENSION_FOLDER = "codeium.codeium-dev-0.0.1"
DARWIN_UNIX_SOCKET_LIMIT = 104
DARWIN_IPC_SOCKET_RESERVE = 20
DARWIN_LS_PIPE_RESERVE = 25
DARWIN_INFO_PLIST = Path("Contents/Info.plist")
DARWIN_PRODUCT_JSON = Path("Contents/Resources/app/product.json")
DARWIN_BOOTSTRAP_FORK = Path("Contents/Resources/app/out/bootstrap-fork.js")
MANAGED_WORKBENCH = Path("Contents/Resources/app/out/vs/workbench/workbench.desktop.main.js")
MANAGED_WORKBENCH_SHA256 = "39fd1303e42d735c59f252c94210a173344c1db497974874631a6fc6007a9080"
MANAGED_RELEASE = ("3.15.14", "cfa79668e1a5e000e036cea74fc23449b0aedec3")
DARWIN_REQUIRED_EXTENSIONS = (
    Path("Contents/Resources/app/extensions/windsurf-auth/dist/extension.js"),
    Path("Contents/Resources/app/extensions/windsurf/dist/extension.js"),
)


def _sha256_file(path):
    digest = hashlib.sha256()
    with path.open("rb") as source:
        while chunk := source.read(64 << 10):
            digest.update(chunk)
    return digest.hexdigest()


def bootstrap_overlay(source, controls):
    with source.open("rb") as bootstrap:
        original = bootstrap.read(LIMIT + 1)
    if (len(original) > LIMIT
            or hashlib.sha256(original).hexdigest() != controls["bootstrapForkSHA256"]
            or original.count(GUARD) != 1):
        raise ValueError("bootstrap does not match the pinned Desktop release")
    overlay = original.replace(GUARD, RESTORED, 1)
    if hashlib.sha256(overlay).hexdigest() != controls["developmentProfile"]["bootstrapOverlaySHA256"]:
        raise ValueError("overlay does not match the verified Desktop profile")
    return overlay


def _write_inert_local_settings_extension(extensions_dir):
    # The published client recognizes this extension identity when
    # reading local URLs. The descriptor has no executable entry.
    marker = extensions_dir / LOCAL_SETTINGS_EXTENSION_FOLDER
    marker.mkdir(mode=0o700)
    (marker / "package.json").write_text(json.dumps({
        "name": "codeium-dev",
        "publisher": "Codeium",
        "version": "0.0.1",
        "displayName": "Magpie Local Settings",
        "engines": {"vscode": "^1.0.0"},
    }, sort_keys=True) + "\n")


def _seed_profile_preferences(user_dir, *, managed=False):
    # Desktop 3.15.14's first-run migration drops an explicit false
    # for Devin Cloud. Record that migration and, for managed profiles,
    # the same optional tutorial preference as the native Skip action.
    storage = user_dir / "globalStorage"
    storage.mkdir(mode=0o700)
    state = storage / "state.vscdb"
    state.touch(mode=0o600, exist_ok=False)
    with closing(sqlite3.connect(state)) as db, db:
        db.execute("PRAGMA user_version = 1")
        db.execute("CREATE TABLE ItemTable (key TEXT UNIQUE ON CONFLICT REPLACE, value BLOB)")
        db.execute("INSERT INTO ItemTable (key, value) VALUES (?, ?)",
                   ("devin.acp.devinCloudForceEnableMigrationComplete", "true"))
        if managed:
            db.execute("INSERT INTO ItemTable (key, value) VALUES (?, ?)",
                       ("windsurfOnboarding", "true"))


def _require_regular_bundle_file(path, label):
    if path.is_symlink() or not path.is_file():
        raise ValueError(f"macOS Desktop bundle is missing {label}")
    return path


def validate_darwin_socket_paths(profile_dir, tmp_dir):
    if len(os.fsencode(profile_dir)) + DARWIN_IPC_SOCKET_RESERVE > DARWIN_UNIX_SOCKET_LIMIT:
        raise ValueError(
            "private profile path is too long for macOS Unix domain sockets (104-byte sun_path limit); "
            "choose a shorter --output path"
        )
    if len(os.fsencode(tmp_dir)) + DARWIN_LS_PIPE_RESERVE > DARWIN_UNIX_SOCKET_LIMIT:
        raise ValueError(
            "private TMPDIR path is too long for macOS language-server pipes (104-byte sun_path limit); "
            "choose a shorter --output path"
        )


def inspect_darwin_app(app_bundle):
    if app_bundle.is_symlink() or not app_bundle.is_dir():
        raise ValueError("macOS Desktop app bundle must be an existing directory (not a symlink)")
    bundle = app_bundle.resolve()
    plist_path = _require_regular_bundle_file(bundle / DARWIN_INFO_PLIST, "Contents/Info.plist")
    try:
        info = plistlib.loads(plist_path.read_bytes())
    except (OSError, plistlib.InvalidFileException, ValueError) as error:
        raise ValueError("cannot parse macOS Desktop Info.plist") from error
    if not isinstance(info, dict):
        raise ValueError("invalid macOS Desktop Info.plist")
    identifier = info.get("CFBundleIdentifier")
    executable_name = info.get("CFBundleExecutable")
    if not isinstance(identifier, str) or not identifier.strip():
        raise ValueError("macOS Desktop Info.plist is missing CFBundleIdentifier")
    if (not isinstance(executable_name, str)
            or not executable_name
            or any(ch in executable_name for ch in ("/", "\\", "\x00"))
            or executable_name in (".", "..")):
        raise ValueError("macOS Desktop Info.plist has an invalid CFBundleExecutable")
    executable = bundle / "Contents/MacOS" / executable_name
    if executable.is_symlink() or not executable.is_file():
        raise ValueError("macOS Desktop executable is missing inside Contents/MacOS")
    exec_stat = executable.lstat()
    if not stat.S_ISREG(exec_stat.st_mode) or exec_stat.st_mode & 0o111 == 0:
        raise ValueError("macOS Desktop executable is not executable")

    product_path = _require_regular_bundle_file(bundle / DARWIN_PRODUCT_JSON, "product.json")
    try:
        product = json.loads(product_path.read_text(encoding="utf-8"))
    except (OSError, json.JSONDecodeError) as error:
        raise ValueError("cannot parse macOS Desktop product.json") from error
    if not isinstance(product, dict):
        raise ValueError("invalid macOS Desktop product.json")
    version = product.get("windsurfVersion") or info.get("CFBundleShortVersionString") or product.get("version")
    commit = product.get("commit")
    if not isinstance(version, str) or not version.strip():
        raise ValueError("macOS Desktop bundle is missing a version string")
    if not isinstance(commit, str) or not commit.strip():
        raise ValueError("macOS Desktop product.json is missing a commit string")

    bootstrap_path = _require_regular_bundle_file(bundle / DARWIN_BOOTSTRAP_FORK, "out/bootstrap-fork.js")
    with bootstrap_path.open("rb") as bootstrap:
        original = bootstrap.read(LIMIT + 1)
    if len(original) > LIMIT or original.count(GUARD) != 1:
        raise ValueError("macOS Desktop bootstrap-fork.js does not have the expected unmodified NLS guard")
    bootstrap_sha256 = hashlib.sha256(original).hexdigest()

    for rel in DARWIN_REQUIRED_EXTENSIONS:
        _require_regular_bundle_file(bundle / rel, str(rel))

    return {
        "path": str(bundle),
        "executable": str(executable),
        "identifier": identifier,
        "version": version,
        "commit": commit,
        "bootstrapForkSHA256": bootstrap_sha256,
    }


def validate_managed_darwin_bundle(bundle_info):
    if (bundle_info["version"], bundle_info["commit"]) != MANAGED_RELEASE:
        raise ValueError("managed enrollment requires the pinned macOS Devin 3.15.14 release")
    workbench = _require_regular_bundle_file(
        Path(bundle_info["path"]) / MANAGED_WORKBENCH, "managed workbench",
    )
    if _sha256_file(workbench) != MANAGED_WORKBENCH_SHA256:
        raise ValueError("managed enrollment requires the pinned macOS workbench")


def write_darwin_profile(staging, destination, bundle_info, *, managed=False):
    profile = staging / "profile"
    extensions = staging / "extensions"
    user = profile / "User"
    directories = {
        "HOME": "home",
        "XDG_CONFIG_HOME": "config",
        "XDG_CACHE_HOME": "cache",
        "XDG_DATA_HOME": "data",
        "XDG_STATE_HOME": "state",
        "TMPDIR": "tmp",
    }
    for name in ("profile", "extensions", "shared-data", "crash-dumps", *directories.values()):
        (staging / name).mkdir(mode=0o700)
    user.mkdir(mode=0o700)
    (user / "settings.json").write_text(json.dumps({
        "codeium.apiServerUrl": "http://localhost:50001",
        "codeium.inferenceApiServerUrl": "http://localhost:50001",
        "codeiumDev.website": "http://localhost:3001",
        "telemetry.telemetryLevel": "off",
        "update.mode": "none",
        "extensions.autoCheckUpdates": False,
        "devin.acp.enabledAgents": {"devin-cli": True, "devin-cloud": False},
        "devin.acp.remoteHosts.enabled": False,
        "devin.acp.remoteHosts.autoConnect": False,
        **({"workbench.startupEditor": "none"} if managed else {}),
    }, indent=2) + "\n")
    _write_inert_local_settings_extension(extensions)
    if managed:
        local = extensions / "magpie.devin-local-enrollment-0.0.1"
        local.mkdir(mode=0o700)
        for template, name in (("desktop_enroll.json", "package.json"),
                               ("desktop_enroll.js", "desktop_enroll.js")):
            source = Path(__file__).resolve().with_name(template)
            if source.is_symlink() or not source.is_file():
                raise ValueError(f"packaged {template} is missing or replaced by a symlink")
            fd = os.open(local / name, os.O_CREAT | os.O_EXCL | os.O_WRONLY, 0o600)
            with os.fdopen(fd, "wb") as output:
                output.write(source.read_bytes())
    _seed_profile_preferences(user, managed=managed)
    launch = {
        "platform": "darwin",
        "executable": bundle_info["executable"],
        "bundle": {
            "path": bundle_info["path"],
            "identifier": bundle_info["identifier"],
            "version": bundle_info["version"],
            "commit": bundle_info["commit"],
            "bootstrapForkSHA256": bundle_info["bootstrapForkSHA256"],
        },
        "argv": [
            f"--user-data-dir={destination / 'profile'}",
            f"--extensions-dir={destination / 'extensions'}",
            f"--shared-data-dir={destination / 'shared-data'}",
            f"--crash-reporter-directory={destination / 'crash-dumps'}",
            "--force-disable-user-env",
            "--disable-updates",
            "--disable-telemetry",
            "--disable-crash-reporter",
        ],
        "environment": {name: str(destination / path) for name, path in directories.items()},
    }
    (staging / "launch.json").write_text(json.dumps(launch, indent=2) + "\n")


def prepare_darwin_app(app_bundle, destination, *, managed=False):
    bundle_info = inspect_darwin_app(app_bundle)
    if managed:
        validate_managed_darwin_bundle(bundle_info)
    raw_dest = destination.absolute()
    destination = raw_dest.parent.resolve() / raw_dest.name
    validate_darwin_socket_paths(destination / "profile", destination / "tmp")
    if os.path.lexists(destination):
        raise FileExistsError(errno.EEXIST, os.strerror(errno.EEXIST), destination)
    # Keep the final directory absent until its launch file and profile are ready.
    with TemporaryDirectory(prefix=".devin-profile-", dir=destination.parent) as temporary:
        staging = Path(temporary) / destination.name
        staging.mkdir(mode=0o700)
        write_darwin_profile(staging, destination, bundle_info, managed=managed)
        os.rename(staging, destination)


def write_profile(destination, overlay=None):
    profile = destination / "profile"
    user = profile / "User"
    directories = {
        "HOME": "home",
        "XDG_CONFIG_HOME": "config",
        "XDG_CACHE_HOME": "cache",
        "XDG_DATA_HOME": "data",
        "XDG_STATE_HOME": "state",
        "XDG_RUNTIME_DIR": "runtime",
        "TMPDIR": "tmp",
    }
    writable = [destination / name for name in ("profile", "extensions", *directories.values())]
    for path in writable:
        path.mkdir(mode=0o700)
    user.mkdir(mode=0o700)
    (user / "settings.json").write_text(json.dumps({
        "codeium.apiServerUrl": "http://localhost:50001",
        "codeium.inferenceApiServerUrl": "http://localhost:50001",
        "codeiumDev.website": "http://localhost:3001",
        "telemetry.telemetryLevel": "off",
        "update.mode": "none",
        "extensions.autoCheckUpdates": False,
        "devin.acp.enabledAgents": {"devin-cli": True, "devin-cloud": False},
    }, indent=2) + "\n")
    launch = {
        "argv": [
            f"--user-data-dir={profile}",
            f"--extensions-dir={destination / 'extensions'}",
        ],
        "environment": {name: str(destination / path) for name, path in directories.items()},
        "readWriteBinds": [[str(path), str(path)] for path in writable],
    }
    if overlay is not None:
        (destination / "bootstrap-fork.js").write_bytes(overlay)
        launch["argv"].append('--extensionEnvironment={"VSCODE_DEV":"1"}')
    else:
        _write_inert_local_settings_extension(destination / "extensions")
        _seed_profile_preferences(user)
        launch["executable"] = "/published/devin-desktop"
        launch["readOnlyBinds"] = [
            [str(destination / "app"), "/published"],
            [str(destination / "app/resources/app/out/bootstrap-fork.js"),
             "/published/resources/app/out/bootstrap-fork.js"],
            [str(destination / "node-modules"), "/published/resources/app/node_modules"],
        ]
    (destination / "launch.json").write_text(json.dumps(launch, indent=2) + "\n")


def prepare(source, destination, controls):
    overlay = bootstrap_overlay(source, controls)
    destination = destination.absolute()
    destination.mkdir(mode=0o700)
    write_profile(destination, overlay)


def extract_app(package, destination):
    with subprocess.Popen(["ar", "p", str(package), "data.tar.xz"], stdout=subprocess.PIPE) as reader:
        with tarfile.open(fileobj=reader.stdout, mode="r|xz") as archive:
            for member in archive:
                path = PurePosixPath(member.name)
                if not path.is_relative_to(APP_ROOT):
                    continue
                relative = path.relative_to(APP_ROOT)
                if ".." in relative.parts or member.islnk():
                    raise ValueError("unexpected path in the pinned Desktop package")
                archive.extract(member.replace(name=str(relative)), destination, filter="data")
        while reader.stdout.read(64 << 10):
            pass
        if reader.wait() != 0:
            raise ValueError("cannot extract the pinned Desktop package")


def expand_dependencies(resources, destination):
    asar = resources / "node_modules.asar"
    shutil.copytree(resources / "node_modules", destination)
    total_size = asar.stat().st_size
    with asar.open("rb") as archive:
        marker, size, padded, length = struct.unpack("<IIII", archive.read(16))
        if marker != 4 or size != padded + 4 or not 0 < length <= padded - 4 < LIMIT:
            raise ValueError("invalid Desktop dependency archive header")
        entries = json.loads(archive.read(length))["files"]
        payload_start = 8 + size

        def unpack(files, relative):
            for name, entry in files.items():
                if name in ("", ".", "..") or any(char in name for char in ("/", "\\", "\x00")):
                    raise ValueError("invalid Desktop dependency archive path")
                path = relative / name
                output = destination / path
                if output.is_symlink() or "link" in entry:
                    raise ValueError("unexpected Desktop dependency link")
                if "files" in entry:
                    output.mkdir(exist_ok=True)
                    unpack(entry["files"], path)
                    continue
                size = entry["size"]
                if not 0 <= size < 100_000_000:
                    raise ValueError("invalid Desktop dependency size")
                if entry.get("unpacked"):
                    source = resources / "node_modules.asar.unpacked" / path
                    if source.is_symlink() or source.stat().st_size != size:
                        raise ValueError("invalid unpacked Desktop dependency")
                    value = source.read_bytes()
                else:
                    offset = payload_start + int(entry["offset"])
                    if not payload_start <= offset <= total_size - size:
                        raise ValueError("invalid Desktop dependency offset")
                    archive.seek(offset)
                    value = archive.read(size)
                integrity = entry.get("integrity")
                if (len(value) != size or integrity and
                        (integrity["algorithm"] != "SHA256" or hashlib.sha256(value).hexdigest() != integrity["hash"])):
                    raise ValueError("Desktop dependency does not match its archive")
                if output.exists():
                    if output.read_bytes() != value:
                        raise ValueError("conflicting packaged Desktop dependency")
                else:
                    output.write_bytes(value)
                if entry.get("executable"):
                    output.chmod(0o755)

        unpack(entries, Path())


def prepare_package(package, destination, controls):
    package = package.resolve()
    if not package.is_file() or package.stat().st_size != controls["debSizeBytes"]:
        raise ValueError("Debian package does not match the pinned Desktop release")
    if _sha256_file(package) != controls["debSHA256"]:
        raise ValueError("Debian package does not match the pinned Desktop release")
    destination = destination.absolute()
    destination.mkdir(mode=0o700)
    try:
        app = destination / "app"
        app.mkdir()
        extract_app(package, app)
        executable = app / "devin-desktop"
        if not executable.is_file() or executable.stat().st_mode & 0o111 == 0:
            raise ValueError("pinned Desktop executable is missing")
        resources = app / "resources/app"
        if _sha256_file(resources / "out/bootstrap-fork.js") != controls["bootstrapForkSHA256"]:
            raise ValueError("bootstrap does not match the pinned Desktop release")
        expand_dependencies(resources, destination / "node-modules")
        write_profile(destination)
    except BaseException:
        shutil.rmtree(destination)
        raise


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    inputs = parser.add_mutually_exclusive_group(required=True)
    inputs.add_argument("--deb", type=Path, help="the original pinned Linux AMD64 Debian package")
    inputs.add_argument("--bootstrap", type=Path, help="prepare only the profile and overlay from an extracted bootstrap")
    inputs.add_argument("--app", type=Path, help="an unmodified signed macOS Devin.app bundle")
    parser.add_argument("--output", type=Path, required=True, help="a new, private profile directory")
    parser.add_argument("--managed", action="store_true",
                        help="install the local enrollment helper in a private macOS profile")
    args = parser.parse_args()
    if args.managed and args.app is None:
        parser.error("--managed requires --app")
    try:
        if args.app is not None:
            prepare_darwin_app(args.app, args.output, managed=args.managed)
        else:
            lock = Path(__file__).with_name("source-lock.json")
            if not lock.is_file():
                lock = lock.parent.parent / "docs/source-lock.json"
            provenance = json.loads(lock.read_text())
            controls = provenance["desktopLocalPortal"]["publishedLinuxControls"]
            if args.deb is not None:
                prepare_package(args.deb, args.output, controls)
            else:
                prepare(args.bootstrap, args.output, controls)
    except (KeyError, OSError, ValueError, tarfile.TarError, struct.error) as error:
        parser.error(str(error))


if __name__ == "__main__":
    main()
