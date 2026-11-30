# Devin

One native `devin-inbound` **0.8.5** package provides Devin ingress, Chat and
Messages execution, account sign-in, models, usage, agent bootstrap and
account-managed bundle lookup. The standard macOS arm64 build also includes
Devin CLI and Devin Desktop and requires SDK API **1.25**. Other standard builds require
SDK API **1.16**. The package requires `final-retry-settings`,
`provider-signin`, `provider-saved-signin` and native ABI **1**. Paid cache keepalive remains off
by default. The package has no community runtime dependencies.

Install the complete build directory with
`magpie plugin sdk add /path/to/plugin-distributions/devin`. Open **Providers →
Add → Subscriptions → Devin** to sign in in a browser or enter a key. Repeat
sign-in from the selected account. To replace an existing Community
subscription, prepare every saved account with `magpie plugin sdk auth import`,
then pass all tickets to `auth transfer`. Magpie keeps the existing provider ID
and account aliases. See [onboarding](docs/ONBOARDING.md#import-a-saved-community-sign-in)
for the checks, rollback and CLI credential requirements. Transfer and rollback
have passed with a local mock. Live verification awaits the Magpie and package
builds.
[Provider setup](docs/PROVIDER-PARITY.md) covers CLI commands, usage and current
donor differences.

In **Settings → Plugins → Devin → Options**, set **Same-account retries**
and **Maximum retry wait (ms)**. Both default to `-1` (inherit Magpie).
Use `0` retries to skip directly to an eligible fallback, or set a wait
ceiling so a longer Devin reset moves on instead of being shortened.
The settings only narrow Magpie's existing budget; they cannot override it.
For CLI use, read `magpie plugin sdk config devin-inbound`, then save the
same JSON object with `maxSameAccountRetries` and/or `maxRetryWaitMs` set,
using `--expected` with the returned version. Keep unrelated keys, including
`server`. Devin CLI TOML files are separate and are not read for retry
settings. The paired-only compatibility build uses Magpie's global policy.

From the monorepo root, on regular usbox with isolated HOME/XDG and pinned
offline Go 1.27.4 caches:

```sh
python3 scripts/check.py devin --sdk /path/to/magpie
python3 scripts/build.py devin --output /tmp/plugin-distributions --sdk /path/to/magpie
```

The output is `/tmp/plugin-distributions/devin`. The package builder API is
`python3 packages/devin/scripts/build.py --output DIRECTORY [--sdk SDK_PATH]`.
SDK selection uses `--sdk`, then `MAGPIE_SDK_SOURCE`, then the adjacent host
checkout. `--paired-only` (0.5.1/API 1.12) builds the provider without agent
wiring and requires the same sign-in capabilities. `--inbound-only`
(0.2.0/API 1.1) builds the codec-only variant. `--agent` aliases the default.

### Standalone Devin CLI through Magpie

On macOS arm64, install the standalone Devin CLI using its normal installer.
In Magpie, open **Agents → Devin CLI**, select a Magpie model or group, and
connect. Running `devin` in a shell with Magpie's connected function, or
`magpie devin-native run`, opens the standalone terminal client. Magpie
launches a loopback portal for that process and supplies local credentials
automatically. The CLI gets its allowed model catalog through Magpie.
Use `devin auth status` to inspect the local sign-in and the Magpie agent
switch to connect or disconnect it.

The CLI continues its local sessions with `devin -r` and `devin -c` from
the standalone client's session store. The launcher honors
`DEVIN_SESSIONS_DIR` and reads the existing `session_store` setting or its
`DEVIN_SESSION_STORE` override. A session already open in
another CLI process stays locked. Continuing a session on a Magpie model
can save that model in the shared history. Magpie keeps its CLI settings,
workspace trust and home in `~/.local/share/magpie/devin-cli`. CLI tools
inherit that profile home. Each process has a separate loopback credential
and runs in-process. Devin's compaction helper uses the model or group
selected for that CLI process. Updating from an older connected CLI
descriptor requires disconnecting that descriptor first, then reconnecting
and reselecting its model after installation. The Devin Desktop switch
controls the existing Devin Local profile. Provider account sign-ins are independent.

### Devin Desktop through Magpie

With Magpie SDK 1.25, the standard macOS arm64 package and signed Devin
Desktop 3.15.14 at `/Applications/Devin.app`, open **Agents → Devin Desktop**
and choose **Connect**. Quit and reopen Devin Desktop, then open the existing
Devin Local chat. Its catalog comes from the gateway key for this binding.
Choose **Disconnect**, then reopen Devin Desktop to return to its original
route. See the [macOS setup](docs/LOCAL-DESKTOP.md#macos-apple-silicon-darwinarm64-existing-profile).

For the Linux AMD64 development package with the portal, profile
prep tool, `devin-desktop-magpie` supervisor script (installed from
`scripts/desktop_launch.py`) and `devin-desktop` agent descriptor, build on
isolated usbox:

```sh
python3 packages/devin/scripts/build.py --desktop-development --sdk /path/to/magpie --output /path/to/new/devin
```

The default Linux build includes `devin-native` only.
Add the devkit directory to `PATH` in the environment that starts the
private Magpie UI and in the shell that runs `magpie devin-desktop run`. If you
symlink the supervisor into `$HOME/.local/bin`, include that directory on both
paths instead. Start the private Magpie UI on
loopback (for example `magpie serve --web`, `magpie web --no-open`, or the
Magpie desktop app with the same private `HOME`/`XDG_*`), open **Agents**,
expand **Not set up** (**Show all N agents** or **Show N more** when collapsed), and turn on the
**Connect Devin Desktop to magpie** switch. Optionally run
`magpie devin-desktop env` with the same private `HOME`/`XDG_*` and any
non-default `MAGPIE_ADDR` (it prints `active=1`,
`MAGPIE_DEVIN_GATEWAY_URL=...`, and `model=` when connected, and produces no
output when disconnected), then start the prepared profile with
`magpie devin-desktop run --launch /path/to/new/profile/launch.json` while
providing `MAGPIE_GATEWAY_KEY`, `MAGPIE_DEVIN_DESKTOP_KEY`, and first-run
`MAGPIE_DEVIN_DESKTOP_LOGIN_CODE` in the supervisor environment or
`launcher.json` (plus the same private `HOME`/`XDG_*` and any non-default
`MAGPIE_ADDR`, or `--gateway`).
The supervisor opens Desktop after its portal process binds every configured
listener. An occupied portal port prevents the launch.

Use a private Magpie instance with the `--desktop-development` kit installed
(or the default Devin SDK distribution when running `desktop-portal` directly)
and a dedicated, model-scoped Magpie gateway key. Pass that key via
`MAGPIE_GATEWAY_KEY` and a separate random local key (at least 24 characters)
via `MAGPIE_DEVIN_DESKTOP_KEY`. The prepared profile expects
`--listen 127.0.0.1:50001 --gateway http://127.0.0.1:PORT`. An optional
`--origin` restricts browser-origin requests to one exact origin;
without it, the portal refuses requests with an Origin header.

For enrollment, also pass `--web-listen 127.0.0.1:3001` and set
`MAGPIE_DEVIN_DESKTOP_LOGIN_CODE` to
`ott$` plus 64 random hexadecimal digits. Enrollment is disabled without
this variable. The code is valid once for up to ten minutes. On subsequent
starts keep the portal key and Magpie profile, but omit the code and web
listener unless enrolling a new profile.

The browser listener only displays instructions; it does not return
secrets or redirect. Stock Desktop sign-in is not supported yet. In a
private Linux `3.15.14` profile with a separate localization overlay,
enrollment, full-stack restart, history restoration and cancellation passed
through Magpie. See [the Linux development setup](docs/LOCAL-DESKTOP.md) for the
artifact pins and the difference from an unchanged client.

The portal serves status and empty local team settings, and sends only
supported catalog and chat requests to Magpie. It does not start an
agent, create cloud sessions, issue vendor tokens, or make a cloud
request. Do not point a working Desktop profile at this development
executable.
See [Desktop evidence and limits](docs/SOURCES.md#desktop-local-portal).

Package-only Python units, from this directory:

```sh
python3 -m unittest discover -s tests -p '*_test.py'
```

Go code, command variants and embedded manifests live in `src`. Author helpers
live in `scripts`, and fixtures live in `tests` and `src/testdata`.
See [account setup and detailed reference](docs/REFERENCE.md#account-setup),
[provenance](docs/SOURCES.md), and [relocation checks and limits](docs/migration/RELOCATION.md).
Historical plans and receipts under `docs/history` retain their original bytes
and refer to their original layouts and snapshots.
