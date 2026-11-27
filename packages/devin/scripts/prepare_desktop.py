"""Prepare a separate Linux Desktop profile without changing the application."""

import argparse
from contextlib import closing
import hashlib
import json
from pathlib import Path, PurePosixPath
import shutil
import sqlite3
import struct
import subprocess
import tarfile


GUARD = b"if(!(process.env.VSCODE_DEV||!e)){try{globalThis._VSCODE_NLS_MESSAGES="
RESTORED = b"if(e){try{globalThis._VSCODE_NLS_MESSAGES="
LIMIT = 4 << 20
APP_ROOT = PurePosixPath("usr/share/devin-desktop")
LOCAL_SETTINGS_EXTENSION_FOLDER = "codeium.codeium-dev-0.0.1"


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
        # The published client recognizes this extension identity when
        # reading local URLs. The descriptor has no executable entry.
        marker = destination / "extensions" / LOCAL_SETTINGS_EXTENSION_FOLDER
        marker.mkdir(mode=0o700)
        (marker / "package.json").write_text(json.dumps({
            "name": "codeium-dev",
            "publisher": "Codeium",
            "version": "0.0.1",
            "displayName": "Magpie Local Settings",
            "engines": {"vscode": "^1.0.0"},
        }, sort_keys=True) + "\n")
        # Desktop 3.15.14's first-run migration drops an explicit false
        # for Devin Cloud. Seed only that marker in the new private profile.
        storage = user / "globalStorage"
        storage.mkdir(mode=0o700)
        state = storage / "state.vscdb"
        state.touch(mode=0o600, exist_ok=False)
        with closing(sqlite3.connect(state)) as db, db:
            db.execute("PRAGMA user_version = 1")
            db.execute("CREATE TABLE ItemTable (key TEXT UNIQUE ON CONFLICT REPLACE, value BLOB)")
            db.execute("INSERT INTO ItemTable (key, value) VALUES (?, ?)",
                       ("devin.acp.devinCloudForceEnableMigrationComplete", "true"))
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
    with package.open("rb") as archive:
        if hashlib.file_digest(archive, "sha256").hexdigest() != controls["debSHA256"]:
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
        with (resources / "out/bootstrap-fork.js").open("rb") as bootstrap:
            if hashlib.file_digest(bootstrap, "sha256").hexdigest() != controls["bootstrapForkSHA256"]:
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
    parser.add_argument("--output", type=Path, required=True, help="a new, private profile directory")
    args = parser.parse_args()
    lock = Path(__file__).with_name("source-lock.json")
    if not lock.is_file():
        lock = lock.parent.parent / "docs/source-lock.json"
    try:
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
