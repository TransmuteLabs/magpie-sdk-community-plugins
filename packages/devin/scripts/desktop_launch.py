#!/usr/bin/env python3
"""Supervise the local Devin Desktop portal and a prepared Linux or macOS Desktop profile."""

from __future__ import annotations

import argparse
from contextlib import closing
from dataclasses import dataclass
import errno
import fcntl
import hashlib
import importlib.util
import ipaddress
import json
import math
import os
from pathlib import Path, PurePosixPath
import plistlib
import re
import secrets
from selectors import DefaultSelector, EVENT_READ
import shutil
import signal
import sqlite3
import stat
import subprocess
import sys
import threading
import time
import unicodedata
from urllib.parse import quote as url_quote, urlsplit


PROG = "devin-desktop-magpie"
VERSION = "0.8.10"
DEFAULT_LISTEN = "127.0.0.1:50001"
DEFAULT_WEB_LISTEN = "127.0.0.1:3001"
DEFAULT_HEALTH_TIMEOUT = 15.0
DEFAULT_SHUTDOWN_TIMEOUT = 10.0

LAUNCHER_CONFIG_SUBDIR = "devin-desktop-magpie"
LAUNCHER_CONFIG_FILENAME = "launcher.json"
MAX_LAUNCHER_CONFIG_BYTES = 16 * 1024
MANAGED_PROFILE_ENV = "MAGPIE_AGENT_PROFILE"
MANAGED_DESKTOP_SUBDIR = "desktop"
DEFAULT_DARWIN_APP = Path("/Applications/Devin.app")
LAUNCHER_CONFIG_FIELDS = frozenset({
    "launch",
    "gatewayKey",
    "clientKey",
    "loginCode",
})

DISPLAY_MOUNT_DIR = "/run/devin-display"
XAUTHORITY_SANDBOX_PATH = f"{DISPLAY_MOUNT_DIR}/Xauthority"
DEFAULT_ELECTRON_COMPAT_FLAGS = (
    "--disable-setuid-sandbox",
    "--disable-gpu",
    "--password-store=basic",
)
WAYLAND_OZONE_FLAG = "--ozone-platform=wayland"

REQUIRED_LAUNCH_KEYS = frozenset({
    "argv",
    "environment",
    "executable",
    "readOnlyBinds",
    "readWriteBinds",
})
REQUIRED_ENV_KEYS = (
    "HOME",
    "XDG_CONFIG_HOME",
    "XDG_CACHE_HOME",
    "XDG_DATA_HOME",
    "XDG_STATE_HOME",
    "XDG_RUNTIME_DIR",
    "TMPDIR",
)
DARWIN_LAUNCH_KEYS = frozenset({
    "platform",
    "executable",
    "bundle",
    "argv",
    "environment",
})
DARWIN_BUNDLE_KEYS = frozenset({
    "path",
    "identifier",
    "version",
    "commit",
    "bootstrapForkSHA256",
})
DARWIN_ENV_KEYS = (
    "HOME",
    "XDG_CONFIG_HOME",
    "XDG_CACHE_HOME",
    "XDG_DATA_HOME",
    "XDG_STATE_HOME",
    "TMPDIR",
)
DARWIN_STATIC_FLAGS = (
    "--force-disable-user-env",
    "--disable-updates",
    "--disable-telemetry",
    "--disable-crash-reporter",
)
DARWIN_UNIX_SOCKET_LIMIT = 104
DARWIN_IPC_SOCKET_RESERVE = 20
DARWIN_LS_PIPE_RESERVE = 25
DARWIN_BOOTSTRAP_LIMIT = 4 << 20
DARWIN_NLS_GUARD = b"if(!(process.env.VSCODE_DEV||!e)){try{globalThis._VSCODE_NLS_MESSAGES="
DARWIN_INFO_PLIST = Path("Contents/Info.plist")
DARWIN_PRODUCT_JSON = Path("Contents/Resources/app/product.json")
DARWIN_BOOTSTRAP_FORK = Path("Contents/Resources/app/out/bootstrap-fork.js")
DARWIN_REQUIRED_EXTENSIONS = (
    Path("Contents/Resources/app/extensions/windsurf-auth/dist/extension.js"),
    Path("Contents/Resources/app/extensions/windsurf/dist/extension.js"),
)
DARWIN_CLOUD_MIGRATION_KEY = "devin.acp.devinCloudForceEnableMigrationComplete"
DARWIN_AUTH_FILES = (
    "1c17cebff7ebbcab3a7e584274ec62048652341047127531c1c6b83e0ae3d5a9",
    "e0f315c188e8f3396eea09d18377e11ce80c7633d02f01ebf9fb408e0aa49ce2",
)
DARWIN_AUTH_SESSION_KEY = 'secret://{"extensionId":"codeium.windsurf-auth","key":"windsurf_auth.sessions"}'
ENROLLMENT_EXTENSION = "magpie.devin-local-enrollment-0.0.1"
ENROLLMENT_SCRIPT = "desktop_enroll.js"
ENROLLMENT_TIMEOUT = 60.0
ENROLLMENT_ATTEMPT_FILES = ("request.json", "enrolled", "refused")
MAX_ENROLLMENT_FILE_BYTES = 1 << 20
MAX_LAUNCH_MANIFEST_BYTES = 64 * 1024
DARWIN_SAFE_ENV_PASSTHROUGH = (
    "USER",
    "LOGNAME",
    "LANG",
    "LC_ALL",
    "LC_CTYPE",
    "__CF_USER_TEXT_ENCODING",
    "TERM",
)
LOOPBACK_NO_PROXY = "localhost,127.0.0.1,::1"
DARWIN_LOOPBACK_BYPASS_LIST = "127.0.0.1;localhost;[::1]"
EXPECTED_EXECUTABLE = "/published/devin-desktop"
EXPECTED_DEV_FLAG = '--extensionEnvironment={"VSCODE_DEV":"1"}'
LOCAL_SETTINGS_EXTENSION = "codeium.codeium-dev"
LOCAL_SETTINGS_EXTENSION_FOLDER = f"{LOCAL_SETTINGS_EXTENSION}-0.0.1"
LOCAL_SETTINGS_SHA256 = "4e6b0972b4f89aa6842f81120ebd0c732d91a8f8665fc5896cfafa2bbb887287"
EXPECTED_RO_TARGETS = (
    "/published",
    "/published/resources/app/out/bootstrap-fork.js",
    "/published/resources/app/node_modules",
)
FORBIDDEN_DESKTOP_ARG_PREFIXES = (
    "--user-data-dir",
    "--extensions-dir",
    "--shared-data-dir",
    "--crash-reporter-directory",
    "--force-disable-user-env",
    "--use-inmemory-secretstorage",
    "--extensionEnvironment",
    "--extensionDevelopmentPath",
    "--proxy-server",
    "--proxy-pac-url",
    "--proxy-bypass-list",
    "--no-proxy-server",
)
SECRET_ENV_NAMES = (
    "MAGPIE_GATEWAY_KEY",
    "MAGPIE_DEVIN_DESKTOP_KEY",
    "MAGPIE_DEVIN_DESKTOP_LOGIN_CODE",
)
FORBIDDEN_DESKTOP_ENV_PREFIXES = (
    "MAGPIE_",
    "DEVIN_",
    "WINDSURF_",
    "OPENAI_",
    "ANTHROPIC_",
)
FORBIDDEN_DESKTOP_ENV_NAMES = frozenset({
    "HTTP_PROXY",
    "HTTPS_PROXY",
    "ALL_PROXY",
    "http_proxy",
    "https_proxy",
    "all_proxy",
    "SSH_AUTH_SOCK",
    "DBUS_SESSION_BUS_ADDRESS",
    "VSCODE_DEV",
})
LOGIN_CODE_RE = re.compile(r"^ott\$[0-9a-fA-F]{64}$")
DISPLAY_RE = re.compile(r"^:([0-9]+)(?:\.[0-9]+)?$")
WAYLAND_RE = re.compile(r"^[A-Za-z0-9._-]+$")


@dataclass(frozen=True)
class LoopbackEndpoint:
    host: str
    port: int
    canonical: str


@dataclass(frozen=True)
class LauncherConfig:
    path: Path | None
    launch: Path | None = None
    gateway_key: str = ""
    client_key: str = ""
    login_code: str = ""


@dataclass(frozen=True)
class PreparedLaunch:
    base_dir: Path
    executable: str
    argv: tuple[str, ...]
    environment: dict[str, str]
    read_only_binds: tuple[tuple[str, str], ...]
    read_write_binds: tuple[tuple[str, str], ...]
    platform: str = "linux"
    bundle_path: Path | None = None
    enrollment_dir: Path | None = None


@dataclass(frozen=True)
class LaunchPlan:
    portal_path: Path
    bwrap_path: Path | None
    gateway_url: str
    listen: LoopbackEndpoint
    web_listen: LoopbackEndpoint | None
    origin: str
    prepared: PreparedLaunch
    portal_argv: tuple[str, ...]
    portal_env: dict[str, str]
    desktop_argv: tuple[str, ...]
    desktop_env: dict[str, str]
    health_timeout: float
    shutdown_timeout: float


def _has_control_or_space(value: str) -> bool:
    return any(ch.isspace() or unicodedata.category(ch).startswith("C") for ch in value)


def _is_clean_text(value: str) -> bool:
    return isinstance(value, str) and "\x00" not in value and "\n" not in value and "\r" not in value


def parse_loopback_address(
    value: str,
    label: str,
    *,
    allow_localhost: bool = False,
) -> LoopbackEndpoint:
    if not isinstance(value, str) or not value or _has_control_or_space(value) or "%" in value:
        raise ValueError(f"{label} must be a loopback host:port address")
    bracketed = value.startswith("[")
    if bracketed:
        closing = value.find("]")
        if closing == -1 or closing + 1 >= len(value) or value[closing + 1] != ":":
            raise ValueError(f"{label} must be a numeric loopback host:port address")
        host_text = value[1:closing]
        port_text = value[closing + 2:]
    else:
        if value.count(":") != 1:
            raise ValueError(f"{label} must be a loopback host:port address")
        host_text, port_text = value.split(":", 1)
    if not port_text.isascii() or not port_text.isdigit():
        raise ValueError(f"{label} must include a valid TCP port")
    port = int(port_text)
    if not 1 <= port <= 65535:
        raise ValueError(f"{label} port must be between 1 and 65535")
    if allow_localhost and not bracketed and host_text == "localhost":
        return LoopbackEndpoint(host="127.0.0.1", port=port, canonical=f"127.0.0.1:{port}")
    try:
        address = ipaddress.ip_address(host_text)
    except ValueError as error:
        if allow_localhost:
            raise ValueError(
                f"{label} must use exact localhost or a numeric loopback IP address"
            ) from error
        raise ValueError(f"{label} must use a numeric loopback IP address") from error
    if not address.is_loopback:
        raise ValueError(f"{label} must be a loopback address")
    canonical = f"[{address}]:{port}" if address.version == 6 else f"{address}:{port}"
    return LoopbackEndpoint(host=str(address), port=port, canonical=canonical)


def parse_gateway_url(value: str) -> tuple[str, LoopbackEndpoint]:
    if not isinstance(value, str) or not value or _has_control_or_space(value):
        raise ValueError(
            "MAGPIE_DEVIN_GATEWAY_URL must be a bare http://localhost:<port> or numeric loopback http:// URL"
        )
    if "?" in value or "#" in value:
        raise ValueError("MAGPIE_DEVIN_GATEWAY_URL must not contain a query or fragment")
    parsed = urlsplit(value)
    if (parsed.scheme != "http"
            or parsed.username is not None
            or parsed.password is not None
            or parsed.path != ""
            or not parsed.netloc):
        raise ValueError("MAGPIE_DEVIN_GATEWAY_URL must be a bare http://<loopback>:<port> origin")
    endpoint = parse_loopback_address(
        parsed.netloc,
        "MAGPIE_DEVIN_GATEWAY_URL",
        allow_localhost=True,
    )
    return f"http://{endpoint.canonical}", endpoint


def parse_origin(value: str) -> str:
    if not value:
        return ""
    if _has_control_or_space(value) or "?" in value or "#" in value:
        raise ValueError("portal origin must be a bare http, https, or vscode-file origin")
    parsed = urlsplit(value)
    if (parsed.scheme not in ("http", "https", "vscode-file")
            or not parsed.netloc
            or parsed.username is not None
            or parsed.password is not None
            or parsed.path != ""):
        raise ValueError("portal origin must be a bare http, https, or vscode-file origin")
    return value


def resolve_launcher_config_path(caller_env: dict[str, str]) -> Path | None:
    xdg_config = caller_env.get("XDG_CONFIG_HOME", "")
    if xdg_config and _is_clean_text(xdg_config) and xdg_config.startswith("/"):
        return Path(xdg_config) / LAUNCHER_CONFIG_SUBDIR / LAUNCHER_CONFIG_FILENAME
    home = caller_env.get("HOME", "")
    if home and _is_clean_text(home) and home.startswith("/"):
        return Path(home) / ".config" / LAUNCHER_CONFIG_SUBDIR / LAUNCHER_CONFIG_FILENAME
    return None


def _no_duplicate_json_keys(pairs: list[tuple[str, object]]) -> dict[str, object]:
    result: dict[str, object] = {}
    for key, value in pairs:
        if key in result:
            raise ValueError("launcher config must not contain duplicate JSON keys")
        result[key] = value
    return result


def load_launcher_config(
    config_path: Path | None,
    *,
    expected_uid: int | None = None,
    require_exists: bool = False,
    allow_login_code: bool = True,
) -> LauncherConfig:
    if config_path is None:
        return LauncherConfig(path=None)
    flags = (
        os.O_RDONLY
        | getattr(os, "O_NOFOLLOW", 0)
        | getattr(os, "O_CLOEXEC", 0)
        | getattr(os, "O_NONBLOCK", 0)
    )
    try:
        fd = os.open(os.fspath(config_path), flags)
    except OSError as error:
        if error.errno == errno.ENOENT:
            if require_exists:
                raise ValueError("managed launcher config is missing") from None
            return LauncherConfig(path=config_path)
        if error.errno in (errno.ELOOP, getattr(errno, "EMLINK", -1)):
            raise ValueError("launcher config must not be a symlink") from None
        if error.errno == errno.ENOTDIR:
            raise ValueError("launcher config parent path is not a directory") from None
        raise ValueError("launcher config is unreadable") from None

    try:
        info = os.fstat(fd)
        if not stat.S_ISREG(info.st_mode):
            raise ValueError("launcher config must be a regular file")
        if require_exists and info.st_nlink != 1:
            raise ValueError("managed launcher config must not have additional links")
        uid = os.geteuid() if expected_uid is None else expected_uid
        if info.st_uid != uid:
            raise ValueError("launcher config must be owned by the current user")
        if stat.S_IMODE(info.st_mode) != 0o600:
            raise ValueError("launcher config must have mode 0600")
        if info.st_size <= 0:
            raise ValueError("launcher config must be a non-empty JSON object")
        if info.st_size > MAX_LAUNCHER_CONFIG_BYTES:
            raise ValueError(
                f"launcher config exceeds maximum size of {MAX_LAUNCHER_CONFIG_BYTES} bytes"
            )
        chunks: list[bytes] = []
        total = 0
        limit = MAX_LAUNCHER_CONFIG_BYTES + 1
        while total < limit:
            chunk = os.read(fd, limit - total)
            if not chunk:
                break
            chunks.append(chunk)
            total += len(chunk)
        data = b"".join(chunks)
        if len(data) > MAX_LAUNCHER_CONFIG_BYTES:
            raise ValueError(
                f"launcher config exceeds maximum size of {MAX_LAUNCHER_CONFIG_BYTES} bytes"
            )
    finally:
        os.close(fd)

    try:
        decoded = data.decode("utf-8")
    except UnicodeDecodeError:
        raise ValueError("launcher config must be valid UTF-8 JSON") from None
    try:
        raw = json.loads(decoded, object_pairs_hook=_no_duplicate_json_keys)
    except json.JSONDecodeError:
        raise ValueError("launcher config must be a valid JSON object") from None
    if not isinstance(raw, dict):
        raise ValueError("launcher config must be a JSON object")

    unknown = sorted(set(raw.keys()) - LAUNCHER_CONFIG_FIELDS)
    if unknown:
        raise ValueError(
            f"launcher config contains unsupported field(s): {', '.join(unknown)}"
        )
    if not allow_login_code and "loginCode" in raw:
        raise ValueError("managed launcher config must not contain loginCode")

    launch_path: Path | None = None
    if "launch" in raw:
        launch_val = raw["launch"]
        if (not isinstance(launch_val, str)
                or not launch_val
                or not _is_clean_text(launch_val)
                or not launch_val.startswith("/")
                or launch_val.endswith("/")
                or ".." in PurePosixPath(launch_val).parts):
            raise ValueError("launcher config field 'launch' must be an absolute path string")
        launch_path = Path(launch_val)

    gateway_key = ""
    if "gatewayKey" in raw:
        val = raw["gatewayKey"]
        if not isinstance(val, str) or not val:
            raise ValueError("launcher config field 'gatewayKey' must be a non-empty string")
        gateway_key = val

    client_key = ""
    if "clientKey" in raw:
        val = raw["clientKey"]
        if not isinstance(val, str) or not val:
            raise ValueError("launcher config field 'clientKey' must be a non-empty string")
        client_key = val

    login_code = ""
    if "loginCode" in raw:
        val = raw["loginCode"]
        if not isinstance(val, str):
            raise ValueError("launcher config field 'loginCode' must be a string")
        login_code = val

    return LauncherConfig(
        path=config_path,
        launch=launch_path,
        gateway_key=gateway_key,
        client_key=client_key,
        login_code=login_code,
    )


def valid_portal_key(value: str) -> bool:
    return isinstance(value, str) and 0 < len(value) <= 256 and not _has_control_or_space(value)


def validate_credentials(gateway_key: str, client_key: str, login_code: str) -> None:
    if not valid_portal_key(gateway_key):
        raise ValueError("explicit MAGPIE_GATEWAY_KEY is required")
    if (not valid_portal_key(client_key)
            or len(client_key) < 24
            or client_key.startswith(("devin-session-token$", "ott$"))
            or client_key == gateway_key):
        raise ValueError(
            "MAGPIE_DEVIN_DESKTOP_KEY must be a separate client key of at least 24 characters"
        )
    if login_code:
        if not LOGIN_CODE_RE.fullmatch(login_code):
            raise ValueError(
                "MAGPIE_DEVIN_DESKTOP_LOGIN_CODE must be ott$ followed by 64 hexadecimal digits"
            )
        secret = login_code[4:]
        if login_code == gateway_key or secret == client_key or secret == gateway_key:
            raise ValueError("MAGPIE_DEVIN_DESKTOP_LOGIN_CODE must be independent of both keys")


def _parse_positive_timeout(value: float, label: str, maximum: float) -> float:
    if not isinstance(value, (int, float)) or not math.isfinite(value) or not 0 < value <= maximum:
        raise ValueError(f"{label} must be between 0 and {maximum} seconds")
    return float(value)


def _require_path_within(raw_path: str, base_dir: Path, label: str, *, expect_dir: bool) -> Path:
    if (not isinstance(raw_path, str)
            or not raw_path
            or not _is_clean_text(raw_path)
            or not raw_path.startswith("/")
            or ".." in PurePosixPath(raw_path).parts):
        raise ValueError(f"{label} must be an absolute path")
    candidate = Path(raw_path)
    if candidate.is_symlink():
        raise ValueError(f"{label} must not be a symlink")
    if expect_dir:
        if not candidate.is_dir():
            raise ValueError(f"{label} must be an existing directory")
    else:
        if not candidate.is_file():
            raise ValueError(f"{label} must be an existing regular file")
    resolved = candidate.resolve()
    if resolved == base_dir or not resolved.is_relative_to(base_dir):
        raise ValueError(f"{label} must stay inside the prepared profile directory")
    return candidate


def _is_loopback_http_origin(value: object) -> bool:
    if not isinstance(value, str) or not value or _has_control_or_space(value) or "?" in value or "#" in value:
        return False
    parsed = urlsplit(value)
    if parsed.scheme != "http" or parsed.username is not None or parsed.password is not None or parsed.path != "":
        return False
    if parsed.netloc.startswith("localhost:"):
        port_text = parsed.netloc.split(":", 1)[1]
        return port_text.isascii() and port_text.isdigit() and 1 <= int(port_text) <= 65535
    try:
        parse_loopback_address(parsed.netloc, "settings endpoint")
    except ValueError:
        return False
    return True


def _validate_settings(
    user_data_dir: Path,
    listen: LoopbackEndpoint,
    web_listen: LoopbackEndpoint | None,
    *,
    require_remote_hosts_disabled: bool = False,
) -> None:
    settings_path = user_data_dir / "User" / "settings.json"
    if settings_path.is_symlink() or not settings_path.is_file():
        raise ValueError("prepared profile is missing User/settings.json")
    resolved = settings_path.resolve()
    if not resolved.is_relative_to(user_data_dir.resolve()):
        raise ValueError("User/settings.json must stay inside the prepared profile")
    try:
        settings = json.loads(settings_path.read_text(encoding="utf-8"))
    except (OSError, json.JSONDecodeError) as error:
        raise ValueError("prepared User/settings.json is unreadable") from error
    if not isinstance(settings, dict):
        raise ValueError("prepared User/settings.json must be a JSON object")

    allowed_api = {f"http://localhost:{listen.port}", f"http://{listen.canonical}"}
    if settings.get("codeium.apiServerUrl") not in allowed_api:
        raise ValueError("prepared settings.json codeium.apiServerUrl does not match --listen")
    if settings.get("codeium.inferenceApiServerUrl") not in allowed_api:
        raise ValueError("prepared settings.json codeium.inferenceApiServerUrl does not match --listen")

    website = settings.get("codeiumDev.website")
    if web_listen is not None:
        allowed_web = {f"http://localhost:{web_listen.port}", f"http://{web_listen.canonical}"}
        if website not in allowed_web:
            raise ValueError("prepared settings.json codeiumDev.website does not match --web-listen")
    elif not _is_loopback_http_origin(website):
        raise ValueError("prepared settings.json codeiumDev.website must point to a loopback origin")

    enabled_agents = settings.get("devin.acp.enabledAgents")
    if not isinstance(enabled_agents, dict) or enabled_agents.get("devin-cloud") is not False:
        raise ValueError("prepared settings.json must keep devin-cloud disabled")
    if require_remote_hosts_disabled:
        if settings.get("devin.acp.remoteHosts.enabled") is not False:
            raise ValueError("prepared settings.json must keep devin.acp.remoteHosts.enabled disabled")
        if settings.get("devin.acp.remoteHosts.autoConnect") is not False:
            raise ValueError("prepared settings.json must keep devin.acp.remoteHosts.autoConnect disabled")
    if settings.get("http.proxy"):
        raise ValueError("prepared settings.json must not configure an external http.proxy")


def _validate_darwin_socket_paths(profile_dir: Path, tmp_dir: Path) -> None:
    if len(os.fsencode(profile_dir)) + DARWIN_IPC_SOCKET_RESERVE > DARWIN_UNIX_SOCKET_LIMIT:
        raise ValueError(
            "prepared profile path exceeds macOS 104-byte Unix domain socket sun_path limit"
        )
    if len(os.fsencode(tmp_dir)) + DARWIN_LS_PIPE_RESERVE > DARWIN_UNIX_SOCKET_LIMIT:
        raise ValueError(
            "prepared TMPDIR path exceeds macOS 104-byte language-server pipe sun_path limit"
        )


def _require_regular_bundle_file(path: Path, label: str) -> Path:
    if path.is_symlink() or not path.is_file():
        raise ValueError(f"macOS Desktop bundle is missing {label}")
    return path


def _validate_darwin_bundle(bundle_raw: object, executable_raw: object) -> tuple[Path, str]:
    if not isinstance(bundle_raw, dict) or set(bundle_raw.keys()) != DARWIN_BUNDLE_KEYS:
        raise ValueError("prepared Darwin launch.json bundle metadata is invalid")
    for key in DARWIN_BUNDLE_KEYS:
        value = bundle_raw[key]
        if not isinstance(value, str) or not value.strip() or not _is_clean_text(value):
            raise ValueError(f"prepared Darwin launch.json bundle.{key} is invalid")
    if (not isinstance(executable_raw, str)
            or not executable_raw.startswith("/")
            or not _is_clean_text(executable_raw)
            or ".." in PurePosixPath(executable_raw).parts):
        raise ValueError("prepared Darwin launch.json executable must be an absolute path")
    bundle_str = bundle_raw["path"]
    if not bundle_str.startswith("/") or ".." in PurePosixPath(bundle_str).parts:
        raise ValueError("prepared Darwin launch.json bundle.path must be an absolute path")
    bundle_path = Path(bundle_str)
    if bundle_path.is_symlink() or not bundle_path.is_dir():
        raise ValueError("prepared macOS Desktop app bundle is missing or replaced by a symlink")
    resolved_bundle = bundle_path.resolve()
    plist_path = _require_regular_bundle_file(resolved_bundle / DARWIN_INFO_PLIST, "Contents/Info.plist")
    try:
        info = plistlib.loads(plist_path.read_bytes())
    except (OSError, plistlib.InvalidFileException, ValueError) as error:
        raise ValueError("cannot parse macOS Desktop Info.plist") from error
    if not isinstance(info, dict):
        raise ValueError("invalid macOS Desktop Info.plist")
    identifier = info.get("CFBundleIdentifier")
    executable_name = info.get("CFBundleExecutable")
    if identifier != bundle_raw["identifier"]:
        raise ValueError("prepared macOS Desktop bundle identifier does not match installed app")
    if (not isinstance(executable_name, str)
            or not executable_name
            or any(ch in executable_name for ch in ("/", "\\", "\x00"))
            or executable_name in (".", "..")):
        raise ValueError("macOS Desktop Info.plist has an invalid CFBundleExecutable")
    expected_executable = resolved_bundle / "Contents/MacOS" / executable_name
    if Path(executable_raw) != expected_executable:
        raise ValueError("prepared Darwin launch.json executable does not match bundle CFBundleExecutable")
    if expected_executable.is_symlink() or not expected_executable.is_file():
        raise ValueError("prepared macOS Desktop executable is missing or replaced by a symlink")
    exec_stat = expected_executable.lstat()
    if not stat.S_ISREG(exec_stat.st_mode) or exec_stat.st_mode & 0o111 == 0:
        raise ValueError("prepared macOS Desktop executable is not executable")

    product_path = _require_regular_bundle_file(resolved_bundle / DARWIN_PRODUCT_JSON, "product.json")
    try:
        product = json.loads(product_path.read_text(encoding="utf-8"))
    except (OSError, json.JSONDecodeError) as error:
        raise ValueError("cannot parse macOS Desktop product.json") from error
    if not isinstance(product, dict):
        raise ValueError("invalid macOS Desktop product.json")
    live_version = product.get("windsurfVersion") or info.get("CFBundleShortVersionString") or product.get("version")
    live_commit = product.get("commit")
    if live_version != bundle_raw["version"] or live_commit != bundle_raw["commit"]:
        raise ValueError(
            "prepared macOS Desktop profile is stale: installed bundle version or commit changed; "
            "re-prepare the profile with prepare_desktop.py --app"
        )

    bootstrap_path = _require_regular_bundle_file(
        resolved_bundle / DARWIN_BOOTSTRAP_FORK, "out/bootstrap-fork.js"
    )
    with bootstrap_path.open("rb") as bootstrap:
        bootstrap_bytes = bootstrap.read(DARWIN_BOOTSTRAP_LIMIT + 1)
    if len(bootstrap_bytes) > DARWIN_BOOTSTRAP_LIMIT or bootstrap_bytes.count(DARWIN_NLS_GUARD) != 1:
        raise ValueError("macOS Desktop bootstrap-fork.js is modified or missing its original NLS guard")
    if hashlib.sha256(bootstrap_bytes).hexdigest() != bundle_raw["bootstrapForkSHA256"]:
        raise ValueError(
            "prepared macOS Desktop profile is stale: bootstrap-fork.js digest changed; "
            "re-prepare the profile with prepare_desktop.py --app"
        )
    for rel in DARWIN_REQUIRED_EXTENSIONS:
        _require_regular_bundle_file(resolved_bundle / rel, str(rel))
    return resolved_bundle, str(expected_executable)


def _validate_darwin_state_vscdb(user_data_dir: Path) -> bool:
    state_path = user_data_dir / "User/globalStorage/state.vscdb"
    if state_path.is_symlink() or not state_path.is_file():
        raise ValueError("prepared macOS profile is missing User/globalStorage/state.vscdb")
    resolved = state_path.resolve()
    if not resolved.is_relative_to(user_data_dir.resolve()):
        raise ValueError("User/globalStorage/state.vscdb must stay inside the prepared profile")
    try:
        with closing(sqlite3.connect(f"file:{url_quote(str(resolved))}?mode=ro", uri=True)) as db:
            row = db.execute(
                "SELECT value FROM ItemTable WHERE key = ?",
                (DARWIN_CLOUD_MIGRATION_KEY,),
            ).fetchone()
            session_exists = db.execute(
                "SELECT 1 FROM ItemTable WHERE key = ? LIMIT 1",
                (DARWIN_AUTH_SESSION_KEY,),
            ).fetchone() is not None
    except sqlite3.Error as error:
        raise ValueError("prepared User/globalStorage/state.vscdb is unreadable") from error
    if row is None or row[0] not in ("true", b"true"):
        raise ValueError(
            "prepared macOS profile is missing the devin-cloud disable migration marker in state.vscdb"
        )
    return session_exists


def _sha256_file(path: Path) -> str:
    digest = hashlib.sha256()
    with path.open("rb") as source:
        while chunk := source.read(64 << 10):
            digest.update(chunk)
    return digest.hexdigest()


def _darwin_auto_enrollment(bundle: Path) -> bool:
    if len(DARWIN_REQUIRED_EXTENSIONS) != len(DARWIN_AUTH_FILES):
        raise ValueError("DARWIN_REQUIRED_EXTENSIONS and DARWIN_AUTH_FILES length mismatch")
    for path, expected in zip(DARWIN_REQUIRED_EXTENSIONS, DARWIN_AUTH_FILES):
        if _sha256_file(bundle / path) != expected:
            return False
    return True


def _sibling_regular_file(name: str, label: str) -> Path:
    sibling = Path(__file__).resolve().with_name(name)
    if sibling.is_symlink() or not sibling.is_file():
        raise ValueError(f"packaged {label} is missing or replaced by a symlink")
    return sibling


def _load_prepare_desktop():
    sibling = _sibling_regular_file("prepare_desktop.py", "prepare_desktop.py")
    for module_name in ("prepare_desktop", "_devin_prepare_desktop"):
        existing = sys.modules.get(module_name)
        existing_file = getattr(existing, "__file__", None)
        if existing is not None and existing_file:
            try:
                if Path(existing_file).resolve() == sibling:
                    return existing
            except OSError:
                pass
    spec = importlib.util.spec_from_file_location("_devin_prepare_desktop", sibling)
    if spec is None or spec.loader is None:
        raise ValueError("cannot load packaged prepare_desktop.py")
    module = importlib.util.module_from_spec(spec)
    sys.modules["_devin_prepare_desktop"] = module
    try:
        # Connect and Open must leave the installed SDK package unchanged.
        # The ordinary source loader writes __pycache__ beside this file.
        exec(compile(sibling.read_bytes(), str(sibling), "exec", dont_inherit=True), module.__dict__)
    except BaseException:
        sys.modules.pop("_devin_prepare_desktop", None)
        raise
    return module


def _validate_darwin_profile_separation(
    base_dir: Path,
    *,
    caller_home: str = "",
    login_home: str = "",
) -> None:
    for home in dict.fromkeys((caller_home, login_home)):
        if not home:
            continue
        try:
            resolved_home = Path(home).resolve()
            if resolved_home == base_dir or resolved_home.is_relative_to(base_dir):
                raise ValueError("prepared profile directory must be separate from caller and login HOME")
            forbidden_global_roots = (
                resolved_home / "Library/Application Support/Devin",
                resolved_home / "Library/Application Support/Devin - Next",
                resolved_home / ".devin",
                resolved_home / ".devin-shared",
                resolved_home / ".codeium",
            )
            for root in forbidden_global_roots:
                if base_dir == root or base_dir.is_relative_to(root) or root.is_relative_to(base_dir):
                    raise ValueError(
                        "prepared macOS profile directory must not overlap a global Devin or Codeium profile"
                    )
        except OSError:
            pass


def _open_private_directory(path: Path, label: str, *, expected_uid: int | None = None) -> os.stat_result:
    flags = (
        os.O_RDONLY
        | getattr(os, "O_DIRECTORY", 0)
        | getattr(os, "O_NOFOLLOW", 0)
        | getattr(os, "O_CLOEXEC", 0)
    )
    try:
        fd = os.open(os.fspath(path), flags)
    except OSError as error:
        if error.errno == errno.ENOENT:
            raise ValueError(f"{label} must already exist as a private mode-0700 directory") from None
        if error.errno in (errno.ELOOP, getattr(errno, "EMLINK", -1)):
            raise ValueError(f"{label} must not be a symlink") from None
        if error.errno == errno.ENOTDIR:
            if path.is_symlink():
                raise ValueError(f"{label} must not be a symlink") from None
            raise ValueError(f"{label} must be a directory") from None
        raise ValueError(f"{label} is unreadable") from None
    try:
        info = os.fstat(fd)
    finally:
        os.close(fd)
    uid = os.geteuid() if expected_uid is None else expected_uid
    if not stat.S_ISDIR(info.st_mode):
        raise ValueError(f"{label} must be a directory")
    if info.st_uid != uid:
        raise ValueError(f"{label} must be owned by the current user")
    if stat.S_IMODE(info.st_mode) != 0o700:
        raise ValueError(f"{label} must have mode 0700")
    return info


def _validate_clean_absolute_path(raw_path: str, label: str) -> Path:
    if (not isinstance(raw_path, str)
            or not raw_path
            or not _is_clean_text(raw_path)
            or not raw_path.startswith("/")
            or raw_path == "/"
            or raw_path.endswith("/")):
        raise ValueError(f"{label} must be a clean absolute path")
    segments = raw_path.split("/")[1:]
    if any(part in ("", ".", "..") for part in segments):
        raise ValueError(f"{label} must be a clean absolute path")
    return Path(raw_path)


def _validate_managed_root(
    root_raw: str,
    *,
    label: str,
    caller_home: str = "",
    login_home: str = "",
    expected_uid: int | None = None,
) -> tuple[Path, Path]:
    raw_root = _validate_clean_absolute_path(root_raw, label)
    info = _open_private_directory(raw_root, label, expected_uid=expected_uid)
    try:
        resolved_root = raw_root.resolve(strict=True)
        resolved_info = resolved_root.stat()
    except OSError:
        raise ValueError(f"{label} could not be resolved") from None
    if not os.path.samestat(info, resolved_info):
        raise ValueError(f"{label} changed during validation")
    _validate_darwin_profile_separation(resolved_root, caller_home=caller_home, login_home=login_home)
    _validate_darwin_profile_separation(
        resolved_root / MANAGED_DESKTOP_SUBDIR,
        caller_home=caller_home,
        login_home=login_home,
    )
    return raw_root, resolved_root


def _validate_existing_managed_desktop_dir(
    desktop_dir: Path,
    *,
    expected_uid: int | None = None,
) -> Path:
    info = _open_private_directory(desktop_dir, "managed Desktop profile directory", expected_uid=expected_uid)
    try:
        resolved = desktop_dir.resolve(strict=True)
        resolved_info = resolved.stat()
    except OSError:
        raise ValueError("managed Desktop profile directory could not be resolved") from None
    if not os.path.samestat(info, resolved_info):
        raise ValueError("managed Desktop profile directory changed during validation")
    return resolved


def _validate_managed_launch_path(
    launch_path: Path,
    raw_root: Path,
    resolved_root: Path,
    *,
    expected_uid: int | None = None,
) -> Path:
    clean_launch = _validate_clean_absolute_path(str(launch_path), "managed launch path")
    allowed_paths = {
        raw_root / MANAGED_DESKTOP_SUBDIR / "launch.json",
        resolved_root / MANAGED_DESKTOP_SUBDIR / "launch.json",
    }
    if clean_launch not in allowed_paths:
        raise ValueError("managed launcher config 'launch' must point to <root>/desktop/launch.json")
    expected_desktop = _validate_existing_managed_desktop_dir(
        resolved_root / MANAGED_DESKTOP_SUBDIR,
        expected_uid=expected_uid,
    )
    if clean_launch.parent.is_symlink() or clean_launch.is_symlink():
        raise ValueError("managed Desktop launch.json path must not use symlinks")
    try:
        resolved_parent = clean_launch.parent.resolve(strict=True)
    except OSError:
        raise ValueError("managed Desktop profile directory is missing") from None
    if resolved_parent != expected_desktop:
        raise ValueError("managed launcher config 'launch' must stay inside <root>/desktop")
    return expected_desktop / "launch.json"


def _validate_darwin_manifest_layout(
    raw: dict[str, object],
    base_dir: Path,
    listen: LoopbackEndpoint,
    web_listen: LoopbackEndpoint | None,
) -> tuple[Path, Path, tuple[str, ...], dict[str, str], bool]:
    argv = raw["argv"]
    expected_prefixes = (
        ("--user-data-dir=", "user-data-dir"),
        ("--extensions-dir=", "extensions-dir"),
        ("--shared-data-dir=", "shared-data-dir"),
        ("--crash-reporter-directory=", "crash-reporter-directory"),
    )
    expected_len = len(expected_prefixes) + len(DARWIN_STATIC_FLAGS)
    if (not isinstance(argv, list)
            or len(argv) != expected_len
            or not all(isinstance(item, str) and item and _is_clean_text(item) for item in argv)):
        raise ValueError("prepared Darwin launch.json argv is invalid")
    dir_paths: dict[str, Path] = {}
    seen_resolved: set[Path] = set()
    for index, (prefix, label) in enumerate(expected_prefixes):
        if not argv[index].startswith(prefix):
            raise ValueError(f"prepared Darwin launch.json argv[{index}] must set {prefix}")
        raw_dir = argv[index].split("=", 1)[1]
        directory = _require_path_within(raw_dir, base_dir, label, expect_dir=True)
        resolved_dir = directory.resolve()
        if resolved_dir in seen_resolved:
            raise ValueError(f"prepared Darwin private directory for {label} overlaps another profile directory")
        seen_resolved.add(resolved_dir)
        dir_paths[label] = directory
    if tuple(argv[len(expected_prefixes):]) != DARWIN_STATIC_FLAGS:
        raise ValueError("prepared Darwin launch.json argv flags do not match the pinned isolation switches")

    extensions_dir = dir_paths["extensions-dir"]
    marker = extensions_dir / LOCAL_SETTINGS_EXTENSION_FOLDER
    _require_path_within(str(marker), base_dir, "local settings extension", expect_dir=True)
    manifest = marker / "package.json"
    _require_path_within(str(manifest), base_dir, "extension descriptor", expect_dir=False)
    with manifest.open("rb") as descriptor:
        digest = hashlib.sha256(descriptor.read(1024)).hexdigest()
    if digest != LOCAL_SETTINGS_SHA256 or set(marker.iterdir()) != {manifest}:
        raise ValueError("prepared local settings extension must be the pinned inert descriptor")

    env = raw["environment"]
    if not isinstance(env, dict) or set(env.keys()) != set(DARWIN_ENV_KEYS):
        raise ValueError("prepared Darwin launch.json environment must define the 6 private directories")
    clean_env: dict[str, str] = {}
    for key in DARWIN_ENV_KEYS:
        value = env[key]
        directory = _require_path_within(value, base_dir, f"environment.{key}", expect_dir=True)
        resolved_dir = directory.resolve()
        if resolved_dir in seen_resolved:
            raise ValueError(f"prepared Darwin private directory for {key} overlaps another profile directory")
        seen_resolved.add(resolved_dir)
        clean_env[key] = value

    user_data_dir = dir_paths["user-data-dir"]
    _validate_darwin_socket_paths(user_data_dir, Path(clean_env["TMPDIR"]))
    _validate_settings(user_data_dir, listen, web_listen, require_remote_hosts_disabled=True)
    has_session = _validate_darwin_state_vscdb(user_data_dir)
    return user_data_dir, extensions_dir, tuple(argv), clean_env, has_session


def _atomic_write_private_file(target: Path, data: bytes, *, mode: int = 0o600) -> None:
    tmp_path = target.parent / f".{target.name}.{secrets.token_hex(8)}.tmp"
    flags = (
        os.O_WRONLY
        | os.O_CREAT
        | os.O_EXCL
        | getattr(os, "O_NOFOLLOW", 0)
        | getattr(os, "O_CLOEXEC", 0)
    )
    fd = os.open(os.fspath(tmp_path), flags, mode)
    try:
        output = os.fdopen(fd, "wb")
    except BaseException:
        os.close(fd)
        tmp_path.unlink(missing_ok=True)
        raise
    try:
        with output:
            output.write(data)
            output.flush()
            os.fchmod(output.fileno(), mode)
            os.fsync(output.fileno())
        os.replace(os.fspath(tmp_path), os.fspath(target))
    except BaseException:
        tmp_path.unlink(missing_ok=True)
        raise


def _lock_enrollment(base_dir: Path, expected_uid: int) -> int:
    lock_path = base_dir / ".enrollment.lock"
    flags = (
        os.O_RDWR
        | os.O_CREAT
        | getattr(os, "O_NOFOLLOW", 0)
        | getattr(os, "O_NONBLOCK", 0)
        | getattr(os, "O_CLOEXEC", 0)
    )
    try:
        fd = os.open(os.fspath(lock_path), flags, 0o600)
    except OSError as error:
        if error.errno in (errno.ELOOP, getattr(errno, "EMLINK", -1)):
            raise ValueError("local enrollment lock must be a private file") from None
        raise ValueError("cannot open local enrollment lock") from error
    try:
        info = os.fstat(fd)
        if (not stat.S_ISREG(info.st_mode) or info.st_uid != expected_uid
                or info.st_nlink != 1 or stat.S_IMODE(info.st_mode) != 0o600):
            raise ValueError("local enrollment lock must be a private file")
        fcntl.flock(fd, fcntl.LOCK_EX | fcntl.LOCK_NB)
    except OSError as error:
        os.close(fd)
        if error.errno in (errno.EAGAIN, errno.EWOULDBLOCK):
            raise ValueError(
                "managed Desktop profile is currently enrolling; retry after enrollment completes"
            ) from None
        raise ValueError("cannot lock local enrollment directory") from error
    except BaseException:
        os.close(fd)
        raise
    return fd


def _refresh_existing_managed_profile(
    launch_path: Path,
    bundle_info: dict[str, str],
    expected_bundle: Path,
    *,
    caller_home: str = "",
    login_home: str = "",
    expected_uid: int | None = None,
) -> None:
    uid = os.geteuid() if expected_uid is None else expected_uid
    read_flags = (
        os.O_RDONLY
        | getattr(os, "O_NOFOLLOW", 0)
        | getattr(os, "O_NONBLOCK", 0)
        | getattr(os, "O_CLOEXEC", 0)
    )
    try:
        fd = os.open(os.fspath(launch_path), read_flags)
    except FileNotFoundError:
        raise ValueError("prepared launch.json must be an existing regular file") from None
    except OSError as error:
        if error.errno in (errno.ELOOP, getattr(errno, "EMLINK", -1)):
            raise ValueError("prepared launch.json must be an existing regular file") from None
        raise ValueError("cannot parse prepared launch.json") from error
    with os.fdopen(fd, "rb") as source:
        launch_info = os.fstat(source.fileno())
        if not stat.S_ISREG(launch_info.st_mode) or launch_info.st_uid != uid or launch_info.st_nlink != 1:
            raise ValueError("prepared launch.json must be an existing regular file")
        raw_bytes = source.read(MAX_LAUNCH_MANIFEST_BYTES + 1)
    if len(raw_bytes) > MAX_LAUNCH_MANIFEST_BYTES:
        raise ValueError("cannot parse prepared launch.json")

    base_dir = launch_path.parent.resolve()
    _validate_darwin_profile_separation(base_dir, caller_home=caller_home, login_home=login_home)
    try:
        raw = json.loads(raw_bytes.decode("utf-8"))
    except (UnicodeDecodeError, json.JSONDecodeError) as error:
        raise ValueError("cannot parse prepared launch.json") from error
    if not isinstance(raw, dict):
        raise ValueError("prepared launch.json must be a JSON object")
    if raw.get("platform") != "darwin" or set(raw.keys()) != DARWIN_LAUNCH_KEYS:
        raise ValueError("prepared launch.json must come from prepare_desktop.py --app for macOS")

    bundle_raw = raw["bundle"]
    if not isinstance(bundle_raw, dict) or set(bundle_raw.keys()) != DARWIN_BUNDLE_KEYS:
        raise ValueError("prepared Darwin launch.json bundle metadata is invalid")
    for key in DARWIN_BUNDLE_KEYS:
        value = bundle_raw[key]
        if not isinstance(value, str) or not value.strip() or not _is_clean_text(value):
            raise ValueError(f"prepared Darwin launch.json bundle.{key} is invalid")
    bundle_str = bundle_raw["path"]
    if not bundle_str.startswith("/") or ".." in PurePosixPath(bundle_str).parts:
        raise ValueError("prepared Darwin launch.json bundle.path must be an absolute path")
    old_bundle_path = Path(bundle_str)
    if old_bundle_path.is_symlink() or not old_bundle_path.is_dir():
        raise ValueError("prepared macOS Desktop app bundle is missing or replaced by a symlink")
    resolved_old_bundle = old_bundle_path.resolve(strict=True)
    if expected_bundle.is_symlink() or not expected_bundle.is_dir():
        raise ValueError("macOS Desktop app bundle must be an existing directory (not a symlink)")
    if resolved_old_bundle != expected_bundle.resolve(strict=True):
        raise ValueError(f"managed macOS Desktop profile must use {expected_bundle}")

    executable_raw = raw["executable"]
    if (not isinstance(executable_raw, str)
            or not executable_raw.startswith("/")
            or not _is_clean_text(executable_raw)
            or ".." in PurePosixPath(executable_raw).parts):
        raise ValueError("prepared Darwin launch.json executable must be an absolute path")
    old_executable = Path(executable_raw)
    if old_executable.parent != resolved_old_bundle / "Contents/MacOS" or old_executable.name in ("", ".", ".."):
        raise ValueError("prepared Darwin launch.json executable does not match bundle CFBundleExecutable")

    _, extensions_dir, _, _, _ = _validate_darwin_manifest_layout(
        raw,
        base_dir,
        parse_loopback_address(DEFAULT_LISTEN, "--listen"),
        None,
    )

    enrollment_dir = extensions_dir / ENROLLMENT_EXTENSION
    try:
        dir_info = enrollment_dir.lstat()
    except FileNotFoundError:
        raise ValueError("prepare a macOS profile with --managed for automatic local enrollment") from None
    except OSError as error:
        raise ValueError("cannot read the prepared local enrollment extension") from error
    if not stat.S_ISDIR(dir_info.st_mode) or dir_info.st_uid != uid or stat.S_IMODE(dir_info.st_mode) != 0o700:
        raise ValueError("local enrollment extension must be a private directory")
    _require_path_within(str(enrollment_dir), base_dir, "local enrollment extension", expect_dir=True)

    enrollment_updates: list[tuple[str, bytes]] = []
    for template, name in (("desktop_enroll.json", "package.json"),
                           (ENROLLMENT_SCRIPT, ENROLLMENT_SCRIPT)):
        expected_bytes = _sibling_regular_file(template, template).read_bytes()
        try:
            item_fd = os.open(os.fspath(enrollment_dir / name), read_flags)
        except FileNotFoundError:
            raise ValueError("prepare a macOS profile with --managed for automatic local enrollment") from None
        except OSError as error:
            if error.errno in (errno.ELOOP, getattr(errno, "EMLINK", -1)):
                raise ValueError("local enrollment extension does not match the prepared profile") from None
            raise ValueError("cannot read the prepared local enrollment extension") from error
        with os.fdopen(item_fd, "rb") as source:
            item_info = os.fstat(source.fileno())
            if (not stat.S_ISREG(item_info.st_mode)
                    or item_info.st_uid != uid
                    or stat.S_IMODE(item_info.st_mode) != 0o600
                    or item_info.st_nlink != 1):
                raise ValueError("local enrollment extension does not match the prepared profile")
            current_bytes = source.read(MAX_ENROLLMENT_FILE_BYTES + 1)
        if len(current_bytes) > MAX_ENROLLMENT_FILE_BYTES:
            raise ValueError("local enrollment extension does not match the prepared profile")
        if current_bytes != expected_bytes:
            enrollment_updates.append((name, expected_bytes))

    refreshed_launch = dict(raw)
    refreshed_launch["executable"] = bundle_info["executable"]
    refreshed_launch["bundle"] = {
        "path": bundle_info["path"],
        "identifier": bundle_info["identifier"],
        "version": bundle_info["version"],
        "commit": bundle_info["commit"],
        "bootstrapForkSHA256": bundle_info["bootstrapForkSHA256"],
    }
    launch_needs_update = refreshed_launch != raw

    if not enrollment_updates and not launch_needs_update:
        return

    try:
        for name, expected_bytes in enrollment_updates:
            _atomic_write_private_file(enrollment_dir / name, expected_bytes, mode=0o600)
        if launch_needs_update:
            payload = (json.dumps(refreshed_launch, indent=2) + "\n").encode("utf-8")
            _atomic_write_private_file(launch_path, payload, mode=0o600)
    except OSError as error:
        raise ValueError(f"cannot refresh managed Desktop profile: {error}") from error


def validate_darwin_launch_manifest(
    launch_path: Path,
    listen: LoopbackEndpoint,
    web_listen: LoopbackEndpoint | None,
    *,
    caller_home: str = "",
    login_home: str = "",
    auto_enroll: bool = False,
    require_managed: bool = False,
    expected_uid: int | None = None,
    expected_bundle: Path | None = None,
) -> PreparedLaunch:
    if launch_path.is_symlink() or not launch_path.is_file():
        raise ValueError("prepared launch.json must be an existing regular file")
    base_dir = launch_path.parent.resolve()
    _validate_darwin_profile_separation(base_dir, caller_home=caller_home, login_home=login_home)
    try:
        raw = json.loads(launch_path.read_text(encoding="utf-8"))
    except (OSError, json.JSONDecodeError) as error:
        raise ValueError("cannot parse prepared launch.json") from error
    if not isinstance(raw, dict):
        raise ValueError("prepared launch.json must be a JSON object")
    if raw.get("platform") != "darwin" or set(raw.keys()) != DARWIN_LAUNCH_KEYS:
        raise ValueError("prepared launch.json must come from prepare_desktop.py --app for macOS")

    resolved_bundle, executable = _validate_darwin_bundle(raw["bundle"], raw["executable"])
    if expected_bundle is not None:
        if expected_bundle.is_symlink() or not expected_bundle.is_dir():
            raise ValueError("macOS Desktop app bundle must be an existing directory (not a symlink)")
        if resolved_bundle != expected_bundle.resolve(strict=True):
            raise ValueError(f"managed macOS Desktop profile must use {expected_bundle}")
    if require_managed:
        prepare_mod = _load_prepare_desktop()
        prepare_mod.validate_managed_darwin_bundle({
            "path": str(resolved_bundle),
            "version": raw["bundle"]["version"],
            "commit": raw["bundle"]["commit"],
        })
        if not _darwin_auto_enrollment(resolved_bundle):
            raise ValueError("managed enrollment requires the pinned macOS Devin auth extensions")

    _, extensions_dir, argv_tuple, clean_env, has_session = _validate_darwin_manifest_layout(
        raw, base_dir, listen, web_listen,
    )
    enrollment_dir = None
    if require_managed:
        candidate_enrollment = extensions_dir / ENROLLMENT_EXTENSION
        _validate_enrollment_extension(candidate_enrollment, expected_uid=expected_uid)
        _require_path_within(str(candidate_enrollment), base_dir, "local enrollment extension", expect_dir=True)
        if auto_enroll and not has_session:
            enrollment_dir = candidate_enrollment
    elif auto_enroll and not has_session and _darwin_auto_enrollment(resolved_bundle):
        enrollment_dir = extensions_dir / ENROLLMENT_EXTENSION
        _validate_enrollment_extension(enrollment_dir, expected_uid=expected_uid)

    return PreparedLaunch(
        base_dir=base_dir,
        executable=executable,
        argv=argv_tuple,
        environment=clean_env,
        read_only_binds=(),
        read_write_binds=(),
        platform="darwin",
        bundle_path=resolved_bundle,
        enrollment_dir=enrollment_dir,
    )


def prepare_managed_profile(
    root_raw: str,
    *,
    app_bundle: Path = DEFAULT_DARWIN_APP,
    caller_env: dict[str, str] | None = None,
    platform: str | None = None,
    expected_uid: int | None = None,
) -> PreparedLaunch:
    active_platform = sys.platform if platform is None else platform
    if active_platform != "darwin":
        raise ValueError("--prepare-managed-profile is supported only on macOS")
    caller_dict = dict(os.environ if caller_env is None else caller_env)
    login_home = darwin_login_home()
    raw_root, resolved_root = _validate_managed_root(
        root_raw,
        label="managed profile root",
        caller_home=caller_dict.get("HOME", ""),
        login_home=login_home,
        expected_uid=expected_uid,
    )
    prepare_mod = _load_prepare_desktop()
    bundle_info = prepare_mod.inspect_darwin_app(app_bundle)
    prepare_mod.validate_managed_darwin_bundle(bundle_info)
    if not _darwin_auto_enrollment(Path(bundle_info["path"])):
        raise ValueError("managed enrollment requires the pinned macOS Devin auth extensions")

    desktop_dir = resolved_root / MANAGED_DESKTOP_SUBDIR
    try:
        os.lstat(desktop_dir)
        desktop_exists = True
    except FileNotFoundError:
        desktop_exists = False
    except OSError as error:
        raise ValueError("managed Desktop profile directory is unreadable") from error

    if not desktop_exists:
        try:
            prepare_mod.prepare_darwin_app(app_bundle, desktop_dir, managed=True)
        except (FileExistsError, OSError) as error:
            raise ValueError(f"cannot create managed Desktop profile: {error}") from error
    launch_path = _validate_managed_launch_path(
        desktop_dir / "launch.json",
        raw_root,
        resolved_root,
        expected_uid=expected_uid,
    )
    # Check membership before creating the lock in an existing directory.
    if not launch_path.is_file():
        raise ValueError("prepared launch.json must be an existing regular file")
    if not (desktop_dir / "extensions" / ENROLLMENT_EXTENSION).exists():
        raise ValueError("prepare a macOS profile with --managed for automatic local enrollment")
    lock_fd = _lock_enrollment(desktop_dir, os.geteuid() if expected_uid is None else expected_uid)
    try:
        if desktop_exists:
            _refresh_existing_managed_profile(
                launch_path,
                bundle_info,
                app_bundle,
                caller_home=caller_dict.get("HOME", ""),
                login_home=login_home,
                expected_uid=expected_uid,
            )
        return validate_darwin_launch_manifest(
            launch_path,
            parse_loopback_address(DEFAULT_LISTEN, "--listen"),
            None,
            caller_home=caller_dict.get("HOME", ""),
            login_home=login_home,
            auto_enroll=True,
            require_managed=True,
            expected_uid=expected_uid,
            expected_bundle=app_bundle,
        )
    finally:
        os.close(lock_fd)


def validate_launch_manifest(
    launch_path: Path,
    listen: LoopbackEndpoint,
    web_listen: LoopbackEndpoint | None,
    *,
    caller_home: str = "",
) -> PreparedLaunch:
    if launch_path.is_symlink() or not launch_path.is_file():
        raise ValueError("prepared launch.json must be an existing regular file")
    base_dir = launch_path.parent.resolve()
    if caller_home:
        try:
            if Path(caller_home).resolve() == base_dir:
                raise ValueError("prepared profile directory must be separate from caller HOME")
        except OSError:
            pass
    try:
        raw = json.loads(launch_path.read_text(encoding="utf-8"))
    except (OSError, json.JSONDecodeError) as error:
        raise ValueError("cannot parse prepared launch.json") from error
    if not isinstance(raw, dict):
        raise ValueError("prepared launch.json must be a JSON object")
    if set(raw.keys()) != REQUIRED_LAUNCH_KEYS:
        raise ValueError(
            "prepared launch.json must come from prepare_desktop.py --deb with executable and readOnlyBinds"
        )

    executable = raw["executable"]
    if executable != EXPECTED_EXECUTABLE:
        raise ValueError("prepared launch.json executable must be /published/devin-desktop")

    argv = raw["argv"]
    if (not isinstance(argv, list)
            or len(argv) not in (2, 3)
            or not all(isinstance(item, str) and item and "\x00" not in item for item in argv)):
        raise ValueError("prepared launch.json argv is invalid")
    if not argv[0].startswith("--user-data-dir=") or not argv[1].startswith("--extensions-dir="):
        raise ValueError("prepared launch.json argv must pin private user-data-dir and extensions-dir")
    user_data_str = argv[0].split("=", 1)[1]
    extensions_str = argv[1].split("=", 1)[1]
    user_data_dir = _require_path_within(user_data_str, base_dir, "user-data-dir", expect_dir=True)
    extensions_dir = _require_path_within(extensions_str, base_dir, "extensions-dir", expect_dir=True)
    development_flag = argv[2] if len(argv) == 3 else None
    uses_local_extension = development_flag != EXPECTED_DEV_FLAG
    if uses_local_extension:
        if development_flag is None:
            marker = extensions_dir / LOCAL_SETTINGS_EXTENSION_FOLDER
        else:
            marker = extensions_dir / LOCAL_SETTINGS_EXTENSION
            if development_flag != f"--extensionDevelopmentPath={marker}":
                raise ValueError("prepared launch.json must name the private local settings extension")
        _require_path_within(str(marker), base_dir, "local settings extension", expect_dir=True)
        manifest = marker / "package.json"
        _require_path_within(str(manifest), base_dir, "extension descriptor", expect_dir=False)
        with manifest.open("rb") as descriptor:
            digest = hashlib.sha256(descriptor.read(1024)).hexdigest()
        if digest != LOCAL_SETTINGS_SHA256 or set(marker.iterdir()) != {manifest}:
            raise ValueError("prepared local settings extension must be the pinned inert descriptor")

    env = raw["environment"]
    if not isinstance(env, dict) or set(env.keys()) != set(REQUIRED_ENV_KEYS):
        raise ValueError("prepared launch.json environment must define the 7 private directories")
    clean_env: dict[str, str] = {}
    private_dirs: list[str] = [user_data_str, extensions_str]
    seen_resolved: set[Path] = {user_data_dir.resolve(), extensions_dir.resolve()}
    if len(seen_resolved) != 2:
        raise ValueError("prepared user-data-dir and extensions-dir must be distinct directories")
    for key in REQUIRED_ENV_KEYS:
        value = env[key]
        directory = _require_path_within(value, base_dir, f"environment.{key}", expect_dir=True)
        resolved = directory.resolve()
        if resolved in seen_resolved:
            raise ValueError(f"prepared private directory for {key} overlaps another profile directory")
        seen_resolved.add(resolved)
        clean_env[key] = value
        private_dirs.append(value)

    ro_raw = raw["readOnlyBinds"]
    if not isinstance(ro_raw, list) or len(ro_raw) != len(EXPECTED_RO_TARGETS):
        raise ValueError("prepared launch.json readOnlyBinds must contain the 3 pinned app mounts")
    ro_binds: list[tuple[str, str]] = []
    for index, pair in enumerate(ro_raw):
        if (not isinstance(pair, list)
                or len(pair) != 2
                or not all(isinstance(part, str) and part and "\x00" not in part for part in pair)):
            raise ValueError("prepared launch.json readOnlyBinds entry is invalid")
        src, dst = pair
        if dst != EXPECTED_RO_TARGETS[index]:
            raise ValueError("prepared launch.json readOnlyBinds targets must match the pinned order")
        expect_dir = index != 1
        src_path = _require_path_within(src, base_dir, f"readOnlyBinds[{index}]", expect_dir=expect_dir)
        if index == 0:
            app_exe = src_path / "devin-desktop"
            if app_exe.is_symlink() or not app_exe.is_file() or not os.access(app_exe, os.X_OK):
                raise ValueError("prepared app directory is missing an executable devin-desktop binary")
        ro_binds.append((src, dst))
    if uses_local_extension:
        original_bootstrap = Path(ro_binds[0][0]) / "resources/app/out/bootstrap-fork.js"
        if Path(ro_binds[1][0]) != original_bootstrap:
            raise ValueError("prepared local settings extension requires the original bootstrap")

    rw_raw = raw["readWriteBinds"]
    if not isinstance(rw_raw, list) or len(rw_raw) != len(private_dirs):
        raise ValueError("prepared launch.json readWriteBinds must list exactly the 9 private directories")
    rw_binds: list[tuple[str, str]] = []
    seen_rw: set[str] = set()
    for index, pair in enumerate(rw_raw):
        if (not isinstance(pair, list)
                or len(pair) != 2
                or not all(isinstance(part, str) and part and "\x00" not in part for part in pair)):
            raise ValueError("prepared launch.json readWriteBinds entry is invalid")
        src, dst = pair
        if src != dst:
            raise ValueError("prepared launch.json readWriteBinds must mount each directory at its exact path")
        _require_path_within(src, base_dir, f"readWriteBinds[{index}]", expect_dir=True)
        if src in seen_rw:
            raise ValueError("prepared launch.json readWriteBinds contains duplicate paths")
        seen_rw.add(src)
        rw_binds.append((src, dst))
    if seen_rw != set(private_dirs):
        raise ValueError("prepared launch.json readWriteBinds does not match the 9 private directories")

    _validate_settings(user_data_dir, listen, web_listen)
    return PreparedLaunch(
        base_dir=base_dir,
        executable=executable,
        argv=tuple(argv),
        environment=clean_env,
        read_only_binds=tuple(ro_binds),
        read_write_binds=tuple(rw_binds),
    )


def validate_extra_desktop_args(extra_args: list[str]) -> tuple[str, ...]:
    cleaned = list(extra_args)
    if cleaned and cleaned[0] == "--":
        cleaned = cleaned[1:]
    for arg in cleaned:
        if not isinstance(arg, str) or "\x00" in arg:
            raise ValueError("Desktop argument contains invalid bytes")
        flag = arg.split("=", 1)[0]
        if flag in FORBIDDEN_DESKTOP_ARG_PREFIXES:
            raise ValueError(f"Desktop argument {flag} cannot override the prepared private profile")
    return tuple(cleaned)


def build_electron_compat_flags(
    extra_args: tuple[str, ...],
    *,
    pure_wayland: bool,
) -> tuple[str, ...]:
    flags: list[str] = []
    if "--disable-setuid-sandbox" not in extra_args:
        flags.append("--disable-setuid-sandbox")
    if "--disable-gpu" not in extra_args:
        flags.append("--disable-gpu")
    if not any(arg == "--password-store" or arg.startswith("--password-store=") for arg in extra_args):
        flags.append("--password-store=basic")
    if pure_wayland and not any(
        arg in ("--ozone-platform", "--ozone-platform-hint")
        or arg.startswith(("--ozone-platform=", "--ozone-platform-hint="))
        for arg in extra_args
    ):
        flags.append(WAYLAND_OZONE_FLAG)
    return tuple(flags)


def _is_unix_socket(path: Path) -> bool:
    try:
        info = path.lstat()
    except OSError:
        return False
    return stat.S_ISSOCK(info.st_mode)


def _validate_readable_regular_file(path: Path, expected_uid: int, *, nofollow: bool) -> None:
    flags = os.O_RDONLY | getattr(os, "O_CLOEXEC", 0) | getattr(os, "O_NONBLOCK", 0)
    if nofollow:
        flags |= getattr(os, "O_NOFOLLOW", 0)
    fd = os.open(os.fspath(path), flags)
    try:
        info = os.fstat(fd)
    finally:
        os.close(fd)
    if not stat.S_ISREG(info.st_mode):
        raise ValueError("not a regular file")
    if info.st_uid != expected_uid:
        raise ValueError("not owned by current user")


def _resolve_explicit_xauthority(raw_xauth: str, expected_uid: int) -> Path:
    if not _is_clean_text(raw_xauth):
        raise ValueError("configured XAUTHORITY path is invalid")
    try:
        resolved = Path(raw_xauth).resolve(strict=True)
    except (OSError, RuntimeError):
        raise ValueError("configured XAUTHORITY file does not exist") from None
    try:
        _validate_readable_regular_file(resolved, expected_uid, nofollow=True)
    except OSError:
        raise ValueError("configured XAUTHORITY file is not readable") from None
    except ValueError as error:
        raise ValueError(f"configured XAUTHORITY file is invalid ({error})") from None
    return resolved


def _find_default_home_xauthority(caller_home: str, expected_uid: int) -> Path | None:
    if not caller_home or not _is_clean_text(caller_home) or not caller_home.startswith("/"):
        return None
    candidate = Path(caller_home) / ".Xauthority"
    try:
        _validate_readable_regular_file(candidate, expected_uid, nofollow=True)
    except (OSError, ValueError):
        return None
    try:
        return candidate.resolve(strict=True)
    except (OSError, RuntimeError):
        return None


def _resolve_wayland_socket(
    wayland_raw: str,
    caller_runtime: str,
) -> tuple[Path, str] | None:
    if not wayland_raw or not _is_clean_text(wayland_raw):
        return None
    if wayland_raw.startswith("/"):
        posix = PurePosixPath(wayland_raw)
        if ".." in posix.parts:
            return None
        candidate = Path(wayland_raw)
        if not _is_unix_socket(candidate):
            return None
        resolved = candidate.resolve()
    else:
        if not caller_runtime or not _is_clean_text(caller_runtime) or not caller_runtime.startswith("/"):
            return None
        rel = PurePosixPath(wayland_raw)
        if not rel.parts or any(part in ("", ".", "..") for part in rel.parts):
            return None
        runtime_dir = Path(caller_runtime)
        candidate = runtime_dir / Path(*rel.parts)
        if not _is_unix_socket(candidate):
            return None
        try:
            resolved_runtime = runtime_dir.resolve()
            resolved = candidate.resolve()
        except (OSError, RuntimeError):
            return None
        if resolved == resolved_runtime or not resolved.is_relative_to(resolved_runtime):
            return None

    socket_name = resolved.name
    if not WAYLAND_RE.fullmatch(socket_name) or socket_name in (".", "..", "Xauthority"):
        socket_name = "wayland-0"
    return resolved, f"{DISPLAY_MOUNT_DIR}/{socket_name}"


def build_desktop_environment_and_display_binds(
    prepared: PreparedLaunch,
    caller_env: dict[str, str],
    *,
    x11_socket_dir: Path = Path("/tmp/.X11-unix"),
    expected_uid: int | None = None,
) -> tuple[dict[str, str], list[tuple[str, str, str]], bool]:
    env = dict(prepared.environment)
    env["PATH"] = "/usr/bin:/bin"
    env["NO_PROXY"] = "localhost,127.0.0.1,::1"
    env["no_proxy"] = "localhost,127.0.0.1,::1"
    for key in ("LC_ALL", "LANG", "TERM"):
        value = caller_env.get(key, "")
        if value and _is_clean_text(value):
            env[key] = value
    if "LC_ALL" not in env and "LANG" not in env:
        env["LC_ALL"] = "C.UTF-8"

    uid = os.geteuid() if expected_uid is None else expected_uid
    binds: list[tuple[str, str, str]] = []
    x11_usable = False

    display = caller_env.get("DISPLAY", "")
    match = DISPLAY_RE.fullmatch(display)
    if match:
        display_num = match.group(1)
        sock = x11_socket_dir / f"X{display_num}"
        if _is_unix_socket(sock):
            x11_usable = True
            binds.append(("--bind", str(sock), f"/tmp/.X11-unix/X{display_num}"))
            env["DISPLAY"] = display
            xauth_raw = caller_env.get("XAUTHORITY", "")
            if xauth_raw:
                xauth_path = _resolve_explicit_xauthority(xauth_raw, uid)
                binds.append(("--ro-bind", str(xauth_path), XAUTHORITY_SANDBOX_PATH))
                env["XAUTHORITY"] = XAUTHORITY_SANDBOX_PATH
            else:
                default_xauth = _find_default_home_xauthority(caller_env.get("HOME", ""), uid)
                if default_xauth is not None:
                    binds.append(("--ro-bind", str(default_xauth), XAUTHORITY_SANDBOX_PATH))
                    env["XAUTHORITY"] = XAUTHORITY_SANDBOX_PATH

    wayland_usable = False
    wayland_raw = caller_env.get("WAYLAND_DISPLAY", "")
    caller_runtime = caller_env.get("XDG_RUNTIME_DIR", "")
    resolved_wl = _resolve_wayland_socket(wayland_raw, caller_runtime)
    if resolved_wl is not None:
        wsock, target = resolved_wl
        wayland_usable = True
        binds.append(("--bind", str(wsock), target))
        env["WAYLAND_DISPLAY"] = target

    if not x11_usable and not wayland_usable:
        raise ValueError(
            "no usable X11 (DISPLAY) or Wayland (WAYLAND_DISPLAY) display socket found; "
            "refusing to start desktop-portal"
        )

    pure_wayland = (not x11_usable) and wayland_usable
    if pure_wayland:
        env["XDG_SESSION_TYPE"] = "wayland"

    return env, binds, pure_wayland


def assert_no_secrets_in_desktop(
    desktop_argv: tuple[str, ...],
    desktop_env: dict[str, str],
    secrets: tuple[str, ...],
    *,
    portal_argv: tuple[str, ...] = (),
    allowed_loopback_proxy: str | None = None,
) -> None:
    allowed_proxy_url = f"http://{allowed_loopback_proxy}" if allowed_loopback_proxy else None
    for key in desktop_env:
        if key in ("NO_PROXY", "no_proxy"):
            if desktop_env[key] != LOOPBACK_NO_PROXY:
                raise ValueError(f"refusing to expose non-loopback {key} to Desktop")
            continue
        if allowed_proxy_url is not None:
            if key in ("HTTP_PROXY", "HTTPS_PROXY", "http_proxy", "https_proxy") and desktop_env[key] == allowed_proxy_url:
                continue
        if (key in SECRET_ENV_NAMES
                or key in FORBIDDEN_DESKTOP_ENV_NAMES
                or key.startswith(FORBIDDEN_DESKTOP_ENV_PREFIXES)):
            raise ValueError(f"refusing to expose forbidden environment variable {key} to Desktop")
    active_secrets = [secret for secret in secrets if secret]
    for secret in active_secrets:
        for key, value in desktop_env.items():
            if secret in key or secret in value:
                raise ValueError("refusing to expose portal or gateway credentials to Desktop")
        for arg in desktop_argv:
            if secret in arg:
                raise ValueError("refusing to expose portal or gateway credentials in Desktop argv")
        for arg in portal_argv:
            if secret in arg:
                raise ValueError("refusing to expose portal or gateway credentials in portal argv")


def _system_mount_args(root_fs: Path = Path("/")) -> list[str]:
    args: list[str] = [
        "--ro-bind", "/usr", "/usr",
    ]
    for name in ("bin", "lib", "lib64"):
        host_entry = root_fs / name
        if host_entry.is_symlink():
            args.extend(["--symlink", os.readlink(host_entry), f"/{name}"])
        elif host_entry.is_dir():
            args.extend(["--ro-bind", f"/{name}", f"/{name}"])
    args.extend([
        "--ro-bind", "/etc/ld.so.cache", "/etc/ld.so.cache",
        "--ro-bind-try", "/etc/hosts", "/etc/hosts",
        "--ro-bind-try", "/etc/nsswitch.conf", "/etc/nsswitch.conf",
        "--ro-bind-try", "/etc/fonts", "/etc/fonts",
        # The bundled local agent initializes native TLS for loopback too.
        "--ro-bind-try", "/etc/ssl/certs/ca-certificates.crt", "/etc/ssl/certs/ca-certificates.crt",
        "--ro-bind-try", "/etc/pki/tls/certs/ca-bundle.crt", "/etc/pki/tls/certs/ca-bundle.crt",
        "--ro-bind-try", "/etc/pki/ca-trust/extracted/pem/tls-ca-bundle.pem",
        "/etc/pki/ca-trust/extracted/pem/tls-ca-bundle.pem",
        "--ro-bind-try", "/etc/ssl/ca-bundle.pem", "/etc/ssl/ca-bundle.pem",
        "--ro-bind-try", "/etc/ssl/cert.pem", "/etc/ssl/cert.pem",
        "--ro-bind-try", "/usr/share/X11", "/usr/share/X11",
        "--proc", "/proc",
        "--dev", "/dev",
        "--tmpfs", "/tmp",
        "--tmpfs", "/home",
        "--tmpfs", "/Users",
        "--tmpfs", "/run",
        "--tmpfs", "/dev/shm",
    ])
    return args


def build_bwrap_command(
    bwrap_path: Path,
    prepared: PreparedLaunch,
    desktop_env: dict[str, str],
    display_binds: list[tuple[str, str, str]],
    compat_flags: tuple[str, ...],
    extra_args: tuple[str, ...],
    *,
    root_fs: Path = Path("/"),
) -> tuple[str, ...]:
    # Stay in the caller's network namespace so Desktop reaches the local portal
    # and Magpie on loopback without --unshare-net or --unshare-all.
    cmd: list[str] = [
        str(bwrap_path),
        "--unshare-user-try",
        "--die-with-parent",
        "--new-session",
        "--cap-drop", "ALL",
    ]
    cmd.extend(_system_mount_args(root_fs))
    for src, dst in prepared.read_only_binds:
        cmd.extend(["--ro-bind", src, dst])
    for src, dst in prepared.read_write_binds:
        cmd.extend(["--bind", src, dst])
    for flag, src, dst in display_binds:
        cmd.extend([flag, src, dst])
    cmd.append("--clearenv")
    for key in sorted(desktop_env):
        cmd.extend(["--setenv", key, desktop_env[key]])
    cmd.extend(["--chdir", desktop_env["HOME"], "--", prepared.executable])
    cmd.extend(prepared.argv)
    cmd.extend(compat_flags)
    cmd.extend(extra_args)
    return tuple(cmd)


def darwin_login_home() -> str:
    import pwd

    uid = os.getuid()
    if uid == 0 or uid != os.geteuid():
        raise ValueError("persistent macOS Desktop requires a regular login user without elevated privileges")
    try:
        home = Path(pwd.getpwuid(uid).pw_dir)
        if not home.is_absolute():
            raise ValueError("macOS login user must have an absolute home directory")
        home = home.resolve(strict=True)
        details = home.stat()
    except (KeyError, OSError) as error:
        raise ValueError("could not resolve the macOS login user's home directory") from error
    if not stat.S_ISDIR(details.st_mode) or details.st_uid != uid:
        raise ValueError("macOS login home must be a directory owned by the login user")
    return str(home)


def build_darwin_desktop_environment(
    prepared: PreparedLaunch,
    caller_env: dict[str, str],
    *,
    deny_proxy: LoopbackEndpoint | None = None,
) -> dict[str, str]:
    desktop_env: dict[str, str] = {}
    desktop_env["PATH"] = "/usr/bin:/bin:/usr/sbin:/sbin"
    for key in DARWIN_SAFE_ENV_PASSTHROUGH:
        val = caller_env.get(key, "")
        if val and _is_clean_text(val):
            desktop_env[key] = val
    desktop_env.update(prepared.environment)
    desktop_env["NO_PROXY"] = LOOPBACK_NO_PROXY
    desktop_env["no_proxy"] = LOOPBACK_NO_PROXY
    if deny_proxy is not None:
        proxy_url = f"http://{deny_proxy.canonical}"
        desktop_env["HTTP_PROXY"] = proxy_url
        desktop_env["HTTPS_PROXY"] = proxy_url
        desktop_env["http_proxy"] = proxy_url
        desktop_env["https_proxy"] = proxy_url
    return desktop_env


def build_darwin_desktop_command(
    prepared: PreparedLaunch,
    extra_args: tuple[str, ...],
    *,
    inmemory_secretstorage: bool = False,
    deny_proxy: LoopbackEndpoint | None = None,
) -> tuple[str, ...]:
    cmd: list[str] = [prepared.executable, *prepared.argv]
    if deny_proxy is not None:
        cmd.append(f"--proxy-server=http://{deny_proxy.canonical}")
        cmd.append(f"--proxy-bypass-list={DARWIN_LOOPBACK_BYPASS_LIST}")
    else:
        cmd.append("--no-proxy-server")
    if inmemory_secretstorage:
        cmd.append("--use-inmemory-secretstorage")
    cmd.extend(extra_args)
    return tuple(cmd)


def build_portal_command(
    portal_path: Path,
    listen: LoopbackEndpoint,
    gateway_url: str,
    web_listen: LoopbackEndpoint | None,
    origin: str,
) -> tuple[str, ...]:
    cmd = [
        str(portal_path),
        "--listen", listen.canonical,
        "--gateway", gateway_url,
    ]
    if web_listen is not None:
        cmd.extend(["--web-listen", web_listen.canonical])
    if origin:
        cmd.extend(["--origin", origin])
    return tuple(cmd)


def build_portal_environment(gateway_key: str, client_key: str, login_code: str) -> dict[str, str]:
    env = {
        "PATH": "/usr/bin:/bin",
        "LC_ALL": "C",
        "MAGPIE_GATEWAY_KEY": gateway_key,
        "MAGPIE_DEVIN_DESKTOP_KEY": client_key,
    }
    if login_code:
        env["MAGPIE_DEVIN_DESKTOP_LOGIN_CODE"] = login_code
    return env


def _require_executable(path: Path, label: str) -> Path:
    if not path.is_file() or not os.access(path, os.X_OK):
        raise ValueError(f"{label} must be an existing executable file: {path}")
    return path


def resolve_portal_path(
    explicit: Path | None,
    caller_env: dict[str, str],
    *,
    allow_env: bool = True,
    require_regular_sibling: bool = False,
) -> Path:
    if explicit is not None:
        return _require_executable(explicit.resolve(), "desktop-portal")
    if allow_env:
        from_env = caller_env.get("MAGPIE_DEVIN_DESKTOP_PORTAL", "")
        if from_env:
            return _require_executable(Path(from_env).resolve(), "desktop-portal")
    sibling = Path(__file__).resolve().with_name("desktop-portal")
    if require_regular_sibling and sibling.is_symlink():
        raise ValueError(f"desktop-portal must not be a symlink: {sibling}")
    return _require_executable(sibling, "desktop-portal")


def resolve_bwrap_path(
    explicit: Path | None,
    caller_env: dict[str, str],
    *,
    allow_env: bool = True,
) -> Path:
    if explicit is not None:
        return _require_executable(explicit.resolve(), "bwrap")
    if allow_env:
        from_env = caller_env.get("MAGPIE_DEVIN_DESKTOP_BWRAP", "")
        if from_env:
            return _require_executable(Path(from_env).resolve(), "bwrap")
    found = shutil.which("bwrap", path=caller_env.get("PATH"))
    if found:
        return _require_executable(Path(found).resolve(), "bwrap")
    return _require_executable(Path("/usr/bin/bwrap"), "bwrap")


def _missing_config_guidance(
    config_path: Path | None,
    *,
    missing_launch: bool,
    missing_gateway_key: bool,
    missing_client_key: bool,
) -> str:
    missing: list[str] = []
    if missing_launch:
        missing.append("launch (--launch, MAGPIE_DEVIN_DESKTOP_LAUNCH, or launcher.json 'launch')")
    if missing_gateway_key:
        missing.append("gatewayKey (MAGPIE_GATEWAY_KEY or launcher.json 'gatewayKey')")
    if missing_client_key:
        missing.append("clientKey (MAGPIE_DEVIN_DESKTOP_KEY or launcher.json 'clientKey')")
    location = (
        str(config_path)
        if config_path is not None
        else f"$XDG_CONFIG_HOME/{LAUNCHER_CONFIG_SUBDIR}/{LAUNCHER_CONFIG_FILENAME} or "
             f"$HOME/.config/{LAUNCHER_CONFIG_SUBDIR}/{LAUNCHER_CONFIG_FILENAME}"
    )
    return (
        f"missing required launcher configuration: {', '.join(missing)}. "
        f"Create a regular mode-0600 JSON file at {location} containing "
        f"launch, gatewayKey, clientKey (and optional loginCode), or supply them via CLI/environment."
    )


def build_launch_plan(
    *,
    launch_path: Path | None = None,
    gateway_url_raw: str,
    gateway_key: str = "",
    client_key: str = "",
    login_code: str = "",
    listen_raw: str = DEFAULT_LISTEN,
    web_listen_raw: str | None = None,
    origin_raw: str = "",
    portal_path: Path | None = None,
    bwrap_path: Path | None = None,
    inmemory_secretstorage: bool = False,
    deny_proxy_raw: str | None = None,
    health_timeout: float = DEFAULT_HEALTH_TIMEOUT,
    shutdown_timeout: float = DEFAULT_SHUTDOWN_TIMEOUT,
    extra_desktop_args: list[str] | None = None,
    caller_env: dict[str, str] | None = None,
    platform: str | None = None,
    x11_socket_dir: Path = Path("/tmp/.X11-unix"),
    root_fs: Path = Path("/"),
    expected_uid: int | None = None,
    darwin_app: Path | None = None,
) -> LaunchPlan:
    active_platform = sys.platform if platform is None else platform
    if active_platform not in ("linux", "darwin"):
        raise ValueError(f"{PROG} supports only Linux and macOS (detected {active_platform})")
    if active_platform == "linux":
        if inmemory_secretstorage:
            raise ValueError("--inmemory-secretstorage is supported only on macOS smoke runs")
        if deny_proxy_raw is not None:
            raise ValueError("--deny-proxy is supported only on macOS smoke runs")
    elif bwrap_path is not None:
        raise ValueError("--bwrap is supported only on Linux")

    env_source = os.environ if caller_env is None else caller_env
    caller_dict = dict(env_source)
    managed_profile = MANAGED_PROFILE_ENV in caller_dict
    managed_login_home = ""
    expected_app: Path | None = None

    if managed_profile:
        if active_platform != "darwin":
            raise ValueError(f"{MANAGED_PROFILE_ENV} is supported only on macOS")
        if launch_path is not None:
            raise ValueError(f"--launch cannot be used with {MANAGED_PROFILE_ENV}")
        if portal_path is not None:
            raise ValueError(f"--portal cannot be used with {MANAGED_PROFILE_ENV}")
        if gateway_key or client_key or login_code:
            raise ValueError(f"manual secret overrides cannot be used with {MANAGED_PROFILE_ENV}")
        if web_listen_raw is not None:
            raise ValueError(f"--web-listen cannot be used with {MANAGED_PROFILE_ENV}")
        if inmemory_secretstorage:
            raise ValueError(f"--inmemory-secretstorage cannot be used with {MANAGED_PROFILE_ENV}")
        managed_login_home = darwin_login_home()
        raw_root, resolved_root = _validate_managed_root(
            caller_dict[MANAGED_PROFILE_ENV],
            label=MANAGED_PROFILE_ENV,
            caller_home=caller_dict.get("HOME", ""),
            login_home=managed_login_home,
            expected_uid=expected_uid,
        )
        config_path: Path | None = resolved_root / LAUNCHER_CONFIG_FILENAME
        config = load_launcher_config(
            config_path,
            expected_uid=expected_uid,
            require_exists=True,
            allow_login_code=False,
        )
        if config.launch is None or not config.gateway_key or not config.client_key:
            raise ValueError(
                "managed launcher config must define launch, gatewayKey, and clientKey"
            )
        effective_launch: Path | None = _validate_managed_launch_path(
            config.launch, raw_root, resolved_root, expected_uid=expected_uid,
        )
        effective_gateway_key = config.gateway_key
        effective_client_key = config.client_key
        effective_login_code = ""
        expected_app = DEFAULT_DARWIN_APP if darwin_app is None else darwin_app
    else:
        config_path = resolve_launcher_config_path(caller_dict)
        config = load_launcher_config(config_path, expected_uid=expected_uid)
        effective_launch = launch_path if launch_path is not None else config.launch
        effective_gateway_key = gateway_key or config.gateway_key
        effective_client_key = client_key or config.client_key
        effective_login_code = login_code or config.login_code

    if effective_launch is None or not effective_gateway_key or not effective_client_key:
        raise ValueError(
            _missing_config_guidance(
                config_path,
                missing_launch=effective_launch is None,
                missing_gateway_key=not effective_gateway_key,
                missing_client_key=not effective_client_key,
            )
        )

    gateway_url, gateway_endpoint = parse_gateway_url(gateway_url_raw)
    listen = parse_loopback_address(listen_raw, "--listen")
    if listen.canonical == gateway_endpoint.canonical:
        raise ValueError("--listen must be distinct from MAGPIE_DEVIN_GATEWAY_URL")

    validate_credentials(effective_gateway_key, effective_client_key, effective_login_code)
    if effective_login_code:
        web_listen = parse_loopback_address(
            DEFAULT_WEB_LISTEN if web_listen_raw is None else web_listen_raw,
            "--web-listen",
        )
        if web_listen.canonical in (listen.canonical, gateway_endpoint.canonical):
            raise ValueError("--web-listen must be distinct from --listen and MAGPIE_DEVIN_GATEWAY_URL")
    else:
        if web_listen_raw is not None:
            raise ValueError("--web-listen requires MAGPIE_DEVIN_DESKTOP_LOGIN_CODE")
        web_listen = None

    origin = parse_origin(origin_raw)
    health_t = _parse_positive_timeout(health_timeout, "--health-timeout", 120.0)
    shutdown_t = _parse_positive_timeout(shutdown_timeout, "--shutdown-timeout", 60.0)

    deny_proxy: LoopbackEndpoint | None = None
    if active_platform == "darwin":
        if inmemory_secretstorage and not effective_login_code:
            raise ValueError(
                "--inmemory-secretstorage is for one-shot smoke enrollment and requires "
                "MAGPIE_DEVIN_DESKTOP_LOGIN_CODE"
            )
        if deny_proxy_raw is not None:
            deny_proxy = parse_loopback_address(deny_proxy_raw, "--deny-proxy")
            used = {listen.canonical, gateway_endpoint.canonical}
            if web_listen is not None:
                used.add(web_listen.canonical)
            if deny_proxy.canonical in used:
                raise ValueError("--deny-proxy must be distinct from portal and gateway addresses")

    resolved_portal = resolve_portal_path(
        portal_path,
        caller_dict,
        allow_env=not managed_profile,
        require_regular_sibling=managed_profile,
    )
    extra_args = validate_extra_desktop_args(extra_desktop_args or [])
    portal_argv = build_portal_command(resolved_portal, listen, gateway_url, web_listen, origin)

    if active_platform == "linux":
        resolved_bwrap: Path | None = resolve_bwrap_path(bwrap_path, caller_dict)
        prepared = validate_launch_manifest(
            effective_launch,
            listen,
            web_listen,
            caller_home=caller_dict.get("HOME", ""),
        )
        desktop_env, display_binds, pure_wayland = build_desktop_environment_and_display_binds(
            prepared,
            caller_dict,
            x11_socket_dir=x11_socket_dir,
            expected_uid=expected_uid,
        )
        compat_flags = build_electron_compat_flags(extra_args, pure_wayland=pure_wayland)
        desktop_argv = build_bwrap_command(
            resolved_bwrap,
            prepared,
            desktop_env,
            display_binds,
            compat_flags,
            extra_args,
            root_fs=root_fs,
        )
    else:
        resolved_bwrap = None
        login_home = managed_login_home if managed_profile else ("" if inmemory_secretstorage else darwin_login_home())
        prepared = validate_darwin_launch_manifest(
            effective_launch,
            listen,
            web_listen,
            caller_home=caller_dict.get("HOME", ""),
            login_home=login_home,
            auto_enroll=not effective_login_code,
            require_managed=managed_profile,
            expected_uid=expected_uid,
            expected_bundle=expected_app,
        )
        if prepared.enrollment_dir is not None:
            effective_login_code = "ott$" + secrets.token_hex(32)
        desktop_env = build_darwin_desktop_environment(
            prepared,
            caller_dict,
            deny_proxy=deny_proxy,
        )
        if login_home:
            # Keychain discovery follows HOME. The profile, application
            # directories, and working directory still use the prepared paths.
            desktop_env["HOME"] = login_home
        desktop_argv = build_darwin_desktop_command(
            prepared,
            extra_args,
            inmemory_secretstorage=inmemory_secretstorage,
            deny_proxy=deny_proxy,
        )

    portal_env = build_portal_environment(
        effective_gateway_key, effective_client_key, effective_login_code,
    )

    assert_no_secrets_in_desktop(
        desktop_argv,
        desktop_env,
        (
            effective_gateway_key,
            effective_client_key,
            effective_login_code,
            config.gateway_key,
            config.client_key,
            config.login_code,
        ),
        portal_argv=portal_argv,
        allowed_loopback_proxy=deny_proxy.canonical if deny_proxy is not None else None,
    )

    return LaunchPlan(
        portal_path=resolved_portal,
        bwrap_path=resolved_bwrap,
        gateway_url=gateway_url,
        listen=listen,
        web_listen=web_listen,
        origin=origin,
        prepared=prepared,
        portal_argv=portal_argv,
        portal_env=portal_env,
        desktop_argv=desktop_argv,
        desktop_env=desktop_env,
        health_timeout=health_t,
        shutdown_timeout=shutdown_t,
    )


def _normalize_exit_code(returncode: int | None) -> int:
    if returncode is None:
        return 1
    if returncode < 0:
        return 128 + (-returncode)
    return returncode


def _clear_enrollment_attempt(directory: Path) -> None:
    for name in ENROLLMENT_ATTEMPT_FILES:
        (directory / name).unlink(missing_ok=True)


def _validate_enrollment_extension(
    directory: Path,
    *,
    expected_uid: int | None = None,
) -> None:
    uid = os.geteuid() if expected_uid is None else expected_uid
    try:
        info = directory.lstat()
        if not stat.S_ISDIR(info.st_mode) or info.st_uid != uid or stat.S_IMODE(info.st_mode) != 0o700:
            raise ValueError("local enrollment extension must be a private directory")
        for template, name in (("desktop_enroll.json", "package.json"),
                               (ENROLLMENT_SCRIPT, ENROLLMENT_SCRIPT)):
            expected = _sibling_regular_file(template, template).read_bytes()
            fd = os.open(directory / name, os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK)
            with os.fdopen(fd, "rb") as source:
                info = os.fstat(source.fileno())
                if (not stat.S_ISREG(info.st_mode) or info.st_uid != uid
                        or stat.S_IMODE(info.st_mode) != 0o600
                        or source.read(len(expected) + 1) != expected):
                    raise ValueError("local enrollment extension does not match the prepared profile")
    except FileNotFoundError:
        raise ValueError("prepare a macOS profile with --managed for automatic local enrollment") from None
    except OSError as error:
        raise ValueError("cannot read the prepared local enrollment extension") from error


def _write_enrollment_request(plan: LaunchPlan, directory: Path) -> None:
    _clear_enrollment_attempt(directory)
    request = {
        "port": plan.listen.port,
        "numericOrigin": f"http://{plan.listen.canonical}",
        "code": plan.portal_env["MAGPIE_DEVIN_DESKTOP_LOGIN_CODE"],
    }
    fd = os.open(directory / "request.json", os.O_WRONLY | os.O_CREAT | os.O_EXCL, 0o600)
    with os.fdopen(fd, "wb") as output:
        output.write(json.dumps(request).encode())


def terminate_process(process: subprocess.Popen[bytes] | None, timeout: float) -> int | None:
    if process is None:
        return None
    if process.poll() is not None:
        return process.returncode
    try:
        os.killpg(process.pid, signal.SIGTERM)
    except (ProcessLookupError, PermissionError):
        try:
            process.terminate()
        except ProcessLookupError:
            pass
    try:
        return process.wait(timeout=timeout)
    except subprocess.TimeoutExpired:
        try:
            os.killpg(process.pid, signal.SIGKILL)
        except (ProcessLookupError, PermissionError):
            try:
                process.kill()
            except ProcessLookupError:
                pass
        return process.wait()


def supervise(
    plan: LaunchPlan,
    *,
    poll_interval: float = 0.05,
) -> int:
    received_signal: list[int] = []

    def _on_signal(signum: int, _frame) -> None:
        if not received_signal:
            received_signal.append(signum)

    install_signals = threading.current_thread() is threading.main_thread()
    previous_sigint = None
    previous_sigterm = None
    if install_signals:
        previous_sigint = signal.getsignal(signal.SIGINT)
        previous_sigterm = signal.getsignal(signal.SIGTERM)
        signal.signal(signal.SIGINT, _on_signal)
        signal.signal(signal.SIGTERM, _on_signal)

    portal: subprocess.Popen[bytes] | None = None
    desktop: subprocess.Popen[bytes] | None = None
    enrollment: Path | None = None
    enrollment_lock: int | None = None
    try:
        enrollment_dir = getattr(plan.prepared, "enrollment_dir", None)
        if enrollment_dir is not None:
            try:
                enrollment_lock = _lock_enrollment(plan.prepared.base_dir, os.geteuid())
                _validate_enrollment_extension(enrollment_dir)
            except (OSError, ValueError) as error:
                print(f"{PROG}: cannot start automatic local enrollment: {error}", file=sys.stderr)
                return 1
        read_fd, write_fd = os.pipe()
        with os.fdopen(read_fd, "rb", buffering=0) as ready_pipe, DefaultSelector() as ready_selector:
            try:
                portal = subprocess.Popen(
                    [*plan.portal_argv, "--ready-fd", str(write_fd)],
                    env=plan.portal_env,
                    cwd=str(plan.prepared.base_dir),
                    pass_fds=(write_fd,),
                    start_new_session=True,
                )
            finally:
                os.close(write_fd)

            ready_selector.register(ready_pipe, EVENT_READ)
            deadline = time.monotonic() + plan.health_timeout
            ready = False
            while not received_signal and (remaining := deadline - time.monotonic()) > 0:
                if ready_selector.select(min(poll_interval, remaining)):
                    ready = ready_pipe.read(1) == b"\x01"
                    break
            if received_signal:
                return 128 + received_signal[0]

        portal_rc = portal.poll()
        if not ready or portal_rc is not None:
            print(
                f"{PROG}: desktop-portal did not announce its listeners ready "
                f"within {plan.health_timeout:.1f}s",
                file=sys.stderr,
            )
            return _normalize_exit_code(portal_rc) or 1

        desktop_proc_env = (
            {"PATH": "/usr/bin:/bin", "LC_ALL": "C"}
            if getattr(plan, "bwrap_path", None) is not None
            else plan.desktop_env
        )
        if enrollment_dir is not None:
            enrollment = enrollment_dir
            try:
                _write_enrollment_request(plan, enrollment)
            except OSError as error:
                print(f"{PROG}: cannot prepare local enrollment request: {error}", file=sys.stderr)
                return 1
        enrollment_deadline = time.monotonic() + ENROLLMENT_TIMEOUT
        waiting_for_enrollment = enrollment is not None
        desktop = subprocess.Popen(
            list(plan.desktop_argv),
            env=desktop_proc_env,
            cwd=plan.prepared.environment["HOME"],
            start_new_session=True,
        )

        while True:
            if received_signal:
                sig = received_signal[0]
                terminate_process(desktop, plan.shutdown_timeout)
                terminate_process(portal, plan.shutdown_timeout)
                return 128 + sig

            if waiting_for_enrollment:
                if (enrollment / "enrolled").is_file():
                    waiting_for_enrollment = False
                elif ((enrollment / "refused").is_file() or desktop.poll() is not None
                        or time.monotonic() >= enrollment_deadline):
                    print(f"{PROG}: Devin did not complete automatic local enrollment", file=sys.stderr)
                    return 1

            desktop_rc = desktop.poll()
            if desktop_rc is not None:
                portal_rc = terminate_process(portal, plan.shutdown_timeout)
                desktop_code = _normalize_exit_code(desktop_rc)
                if desktop_code != 0:
                    return desktop_code
                portal_code = _normalize_exit_code(portal_rc)
                if portal_rc not in (0, -signal.SIGTERM):
                    print(
                        f"{PROG}: desktop-portal exited abnormally during shutdown (exit {portal_code})",
                        file=sys.stderr,
                    )
                    return portal_code or 1
                return 0

            portal_rc = portal.poll()
            if portal_rc is not None:
                portal_code = _normalize_exit_code(portal_rc)
                print(
                    f"{PROG}: desktop-portal exited while Desktop was running (exit {portal_code})",
                    file=sys.stderr,
                )
                terminate_process(desktop, plan.shutdown_timeout)
                return portal_code or 1

            time.sleep(poll_interval)
    finally:
        terminate_process(desktop, plan.shutdown_timeout)
        terminate_process(portal, plan.shutdown_timeout)
        try:
            if enrollment is not None:
                _clear_enrollment_attempt(enrollment)
        finally:
            if enrollment_lock is not None:
                os.close(enrollment_lock)
            if install_signals:
                signal.signal(signal.SIGINT, previous_sigint)
                signal.signal(signal.SIGTERM, previous_sigterm)


def build_parser() -> argparse.ArgumentParser:
    parser = argparse.ArgumentParser(
        prog=PROG,
        description=(
            "Supervise desktop-portal and launch a prepared Linux or macOS Devin Desktop "
            "profile against a loopback Magpie gateway."
        ),
    )
    parser.add_argument("--version", action="version", version=f"{PROG} {VERSION} (linux, darwin)")
    parser.add_argument(
        "--prepare-managed-profile",
        default=None,
        metavar="ROOT",
        help=(
            "macOS: create, refresh, or validate <ROOT>/desktop/launch.json inside a host-owned "
            "mode-0700 profile root"
        ),
    )
    parser.add_argument(
        "--launch",
        type=Path,
        default=None,
        help="path to prepared launch.json (defaults to MAGPIE_DEVIN_DESKTOP_LAUNCH or launcher.json)",
    )
    parser.add_argument(
        "--gateway",
        default=None,
        help="loopback http:// Magpie gateway URL (exact localhost or numeric loopback IP; defaults to MAGPIE_DEVIN_GATEWAY_URL)",
    )
    parser.add_argument(
        "--listen",
        default=DEFAULT_LISTEN,
        help=f"numeric loopback address for desktop-portal API (default {DEFAULT_LISTEN})",
    )
    parser.add_argument(
        "--web-listen",
        default=None,
        help=f"numeric loopback address for enrollment web helper (default {DEFAULT_WEB_LISTEN} when login code is set)",
    )
    parser.add_argument(
        "--origin",
        default="",
        help="optional exact Desktop client origin forwarded to desktop-portal",
    )
    parser.add_argument(
        "--portal",
        type=Path,
        default=None,
        help="path to desktop-portal binary (defaults to MAGPIE_DEVIN_DESKTOP_PORTAL or sibling desktop-portal)",
    )
    parser.add_argument(
        "--bwrap",
        type=Path,
        default=None,
        help="path to bwrap binary on Linux (defaults to MAGPIE_DEVIN_DESKTOP_BWRAP or PATH)",
    )
    parser.add_argument(
        "--inmemory-secretstorage",
        action="store_true",
        help=(
            "macOS one-shot smoke flag: pass --use-inmemory-secretstorage so Electron skips "
            "Keychain; requires a login code and does not persist sessions"
        ),
    )
    parser.add_argument(
        "--deny-proxy",
        default=None,
        help=(
            "macOS advisory smoke flag: numeric loopback address of a local deny-proxy "
            "(sets --proxy-server and HTTP_PROXY/HTTPS_PROXY with loopback bypass)"
        ),
    )
    parser.add_argument(
        "--health-timeout",
        type=float,
        default=DEFAULT_HEALTH_TIMEOUT,
        help=f"seconds to wait for desktop-portal to bind its listeners (default {DEFAULT_HEALTH_TIMEOUT})",
    )
    parser.add_argument(
        "--shutdown-timeout",
        type=float,
        default=DEFAULT_SHUTDOWN_TIMEOUT,
        help=f"seconds to wait after SIGTERM before SIGKILL (default {DEFAULT_SHUTDOWN_TIMEOUT})",
    )
    parser.add_argument(
        "desktop_args",
        nargs=argparse.REMAINDER,
        help="optional extra Desktop arguments after --",
    )
    return parser


def main(
    argv: list[str] | None = None,
    *,
    caller_env: dict[str, str] | None = None,
    platform: str | None = None,
    x11_socket_dir: Path = Path("/tmp/.X11-unix"),
    root_fs: Path = Path("/"),
    expected_uid: int | None = None,
    darwin_app: Path | None = None,
) -> int:
    raw_argv = list(sys.argv[1:] if argv is None else argv)
    if "--" in raw_argv:
        split_at = raw_argv.index("--")
        launcher_argv = raw_argv[:split_at]
        forwarded_desktop_args = raw_argv[split_at + 1:]
    else:
        launcher_argv = raw_argv
        forwarded_desktop_args = []

    parser = build_parser()
    args = parser.parse_args(launcher_argv)
    env = os.environ if caller_env is None else caller_env

    extra_desktop_args = list(args.desktop_args) + forwarded_desktop_args
    if args.prepare_managed_profile is not None:
        only_prepare = (
            "--" not in raw_argv
            and (
                (len(launcher_argv) == 2 and launcher_argv[0] == "--prepare-managed-profile")
                or (len(launcher_argv) == 1 and launcher_argv[0].startswith("--prepare-managed-profile="))
            )
        )
        if not only_prepare or extra_desktop_args:
            print(f"{PROG}: --prepare-managed-profile cannot be combined with launch options", file=sys.stderr)
            return 2
        try:
            prepare_managed_profile(
                args.prepare_managed_profile,
                app_bundle=DEFAULT_DARWIN_APP if darwin_app is None else darwin_app,
                caller_env=dict(env),
                platform=platform,
                expected_uid=expected_uid,
            )
        except ValueError as error:
            print(f"{PROG}: {error}", file=sys.stderr)
            return 2
        return 0

    managed_profile = MANAGED_PROFILE_ENV in env
    launch_path = args.launch
    if managed_profile:
        if args.gateway is not None:
            print(f"{PROG}: --gateway cannot be used with {MANAGED_PROFILE_ENV}", file=sys.stderr)
            return 2
        gateway_key = ""
        client_key = ""
        login_code = ""
    else:
        if launch_path is None:
            env_launch = env.get("MAGPIE_DEVIN_DESKTOP_LAUNCH", "")
            if env_launch:
                launch_path = Path(env_launch)
        gateway_key = env.get("MAGPIE_GATEWAY_KEY", "")
        client_key = env.get("MAGPIE_DEVIN_DESKTOP_KEY", "")
        login_code = env.get("MAGPIE_DEVIN_DESKTOP_LOGIN_CODE", "")
    gateway_url = args.gateway if args.gateway is not None else env.get("MAGPIE_DEVIN_GATEWAY_URL", "")

    try:
        plan = build_launch_plan(
            launch_path=launch_path,
            gateway_url_raw=gateway_url,
            gateway_key=gateway_key,
            client_key=client_key,
            login_code=login_code,
            listen_raw=args.listen,
            web_listen_raw=args.web_listen,
            origin_raw=args.origin,
            portal_path=args.portal,
            bwrap_path=args.bwrap,
            inmemory_secretstorage=args.inmemory_secretstorage,
            deny_proxy_raw=args.deny_proxy,
            health_timeout=args.health_timeout,
            shutdown_timeout=args.shutdown_timeout,
            extra_desktop_args=extra_desktop_args,
            caller_env=dict(env),
            platform=platform,
            x11_socket_dir=x11_socket_dir,
            root_fs=root_fs,
            expected_uid=expected_uid,
            darwin_app=darwin_app,
        )
    except ValueError as error:
        print(f"{PROG}: {error}", file=sys.stderr)
        return 2

    return supervise(plan)


if __name__ == "__main__":
    raise SystemExit(main())
