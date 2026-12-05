"""Build the Devin native distribution. Run only in the usbox workspace."""

import argparse
import json
from pathlib import Path
import subprocess
import sys

PACKAGE = Path(__file__).resolve().parents[1]
DESKTOP_AGENT = "desktop-agent.json"
DESKTOP_REGISTRY_AGENT = "desktop-registry-agent.json"
DESKTOP_SUPERVISOR = "scripts/desktop_launch.py"
DESKTOP_SUPERVISOR_NAME = "devin-desktop-magpie"
DESKTOP_DEVELOPMENT_PLATFORMS = ("linux/amd64", "darwin/arm64")
DESKTOP_API = 23
DESKTOP_REGISTRY_API = 25
sys.path.insert(0, str(PACKAGE.parents[1] / "scripts"))

from _workspace import build_environment
from provenance import _identity, apply_stock_cli_profile, source_lock


def build(destination, inbound_only=False, agent=True, sdk=None, desktop_development=False, stock_cli_profile=None):
    source = PACKAGE / "src"
    manifest_name = "magpie-inbound.json" if inbound_only else "magpie-agent.json" if agent else "magpie-plugin.json"
    provenance = source_lock(PACKAGE, manifest_name)
    if stock_cli_profile is None:
        stock_cli_profile = agent and not inbound_only
    supervisor_source = PACKAGE / DESKTOP_SUPERVISOR
    with build_environment(PACKAGE, sdk) as (env, _):
        target = json.loads(subprocess.check_output(
            ["go", "env", "-json", "GOOS", "GOARCH", "CGO_ENABLED"],
            cwd=source, env=env, text=True,
        ))
        if target["CGO_ENABLED"] != "1":
            raise SystemExit("native authoring requires CGO_ENABLED=1 and a target C compiler")
        platform = target["GOOS"] + "/" + target["GOARCH"]
        manifest = json.loads((source / manifest_name).read_text())
        if platform not in manifest["compatibility"]["platforms"]:
            raise SystemExit("unsupported native distribution platform: " + platform)
        if desktop_development and (inbound_only or not agent or platform not in DESKTOP_DEVELOPMENT_PLATFORMS):
            raise SystemExit(
                "Desktop development requires the complete linux/amd64 or darwin/arm64 distribution"
            )
        include_desktop = desktop_development or (platform == "darwin/arm64" and agent and not inbound_only)
        if include_desktop:
            if supervisor_source.is_symlink() or not supervisor_source.is_file():
                raise SystemExit("Desktop distribution requires " + DESKTOP_SUPERVISOR)
            desktop_agent = json.loads((source / DESKTOP_AGENT).read_text())
            api = DESKTOP_API
            if target["GOOS"] != "darwin":
                del desktop_agent["launch"]["managedProfile"]
            else:
                api = DESKTOP_REGISTRY_API
                desktop_agent = json.loads((source / DESKTOP_REGISTRY_AGENT).read_text())
                cli_agent, = (item for item in manifest["agents"] if item["id"] == "devin-native")
                cli_agent["name"] = "Devin CLI"
                cli_agent["launch"].update(executable="desktop-portal", args={"--magpie-mode": "cli"})
                del cli_agent["launch"]["plain"]
            manifest["contract"]["version"]["minor"] = api
            manifest["compatibility"]["hostAPI"] = f"^1.{api}"
            agents = manifest.setdefault("agents", [])
            if any(item.get("id") == desktop_agent.get("id") for item in agents):
                raise SystemExit("duplicate Desktop agent descriptor")
            manifest["agents"] = [*agents, desktop_agent]
        if stock_cli_profile:
            if not agent or inbound_only or target["GOOS"] not in ("darwin", "linux"):
                raise SystemExit("The stock Devin CLI profile requires a complete Linux or macOS distribution")
            apply_stock_cli_profile(manifest, source)
        provenance["plugin"] = _identity(manifest)
        suffix = {"darwin": ".dylib", "windows": ".dll"}.get(target["GOOS"], ".so")
        destination = Path(destination).resolve()
        destination.mkdir(parents=True, exist_ok=not include_desktop)
        entry = "plugin" + suffix
        native_entry = (
            "./cmd/native-inbound" if inbound_only
            else "./cmd/native-agent-desktop" if include_desktop
            else "./cmd/native-agent" if agent
            else "./cmd/native"
        )
        subprocess.run([
            "go", "build", "-mod=readonly", "-trimpath", "-buildmode=c-shared",
            *(["-ldflags=-X main.stockCLIProfile=enabled"] if stock_cli_profile else []),
            "-o", str(destination / entry),
            native_entry,
        ], cwd=source, env=env, check=True)
        if include_desktop or stock_cli_profile:
            subprocess.run([
                "go", "build", "-mod=readonly", "-trimpath",
                "-o", str(destination / "desktop-portal"), "./cmd/desktop-portal",
            ], cwd=source, env=env, check=True)
    manifest["entry"] = entry
    manifest["compatibility"]["platforms"] = [platform]
    (destination / "magpie-plugin.json").write_text(json.dumps(manifest, indent=2) + "\n")
    metadata = json.loads((PACKAGE / "package.json").read_text())
    metadata["version"] = manifest["version"]
    (destination / "package.json").write_text(json.dumps(metadata, indent=2) + "\n")
    for name in ("LICENSE", "docs/SOURCES.md", "docs/ONBOARDING.md", "docs/EXECUTION-FACTS.md", "docs/DONOR-MATRIX.md",
                 "docs/PROVIDER-PARITY.md", "docs/CLIPROXY-PROVIDER-CHECK.md",
                 "docs/history/DELIVERY-EVIDENCE.md", "docs/CACHE-KEEPALIVE.md",
                 "docs/history/CACHE-KEEPALIVE-EVIDENCE.md", "docs/history/GEMINI-SIGNATURE-EVIDENCE.md",
                 "docs/history/DOMAIN-COMPLETION-EVIDENCE.md"):
        (destination / Path(name).name).write_bytes((PACKAGE / name).read_bytes())
    (destination / "source-lock.json").write_text(json.dumps(provenance, indent=2) + "\n")
    if include_desktop:
        for name in ("docs/LOCAL-DESKTOP.md", "scripts/prepare_desktop.py",
                     "scripts/desktop_enroll.json", "scripts/desktop_enroll.js"):
            (destination / Path(name).name).write_bytes((PACKAGE / name).read_bytes())
        supervisor = destination / DESKTOP_SUPERVISOR_NAME
        supervisor.write_bytes(supervisor_source.read_bytes())
        supervisor.chmod(0o755)
    (destination / "plugin.h").unlink(missing_ok=True)
    print(json.dumps({"directory": str(destination), "platform": platform, "entry": entry}))


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--output", required=True, type=Path)
    parser.add_argument("--sdk", type=Path)
    parser.add_argument("--desktop-development", action="store_true",
                        help="include Desktop on Linux amd64 (included by default on macOS arm64)")
    profile = parser.add_mutually_exclusive_group()
    profile.add_argument("--stock-cli-profile", dest="stock_cli_profile", action="store_true",
                         help="explicit alias for the complete stock profile (SDK 1.26)")
    profile.add_argument("--legacy-cli-profile", dest="stock_cli_profile", action="store_false",
                         help="build the 0.8.13 launcher-based complete distribution for local fixtures")
    parser.set_defaults(stock_cli_profile=None)
    mode = parser.add_mutually_exclusive_group()
    mode.add_argument("--inbound-only", action="store_true")
    mode.add_argument("--paired-only", action="store_true")
    mode.add_argument("--agent", action="store_true", help="explicit alias for the complete default package")
    args = parser.parse_args()
    build(args.output, inbound_only=args.inbound_only, agent=not args.paired_only, sdk=args.sdk,
          desktop_development=args.desktop_development, stock_cli_profile=args.stock_cli_profile)
