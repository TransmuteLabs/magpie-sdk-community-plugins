# Devin Desktop through Magpie

On macOS the SDK plans a Devin Local entry in the existing Desktop profile's
local registry. The Linux development setup below uses a separate test
profile. The verified Linux combination is
Linux AMD64 Desktop `3.15.14`, SDK Devin `0.8.4` and Magpie `1b9af1e67`
(receipt `00985250`). The provider and credentials were synthetic.
There is no vendor proxy, ACP endpoint, cloud agent, token migration or
cloud JWT in this setup.

## Set up a private Magpie

Run Magpie, the portal and Desktop in the same isolated Linux environment
with a private display and loopback network. Give Magpie its own private
HOME, XDG directories and temporary directory, distinct from Desktop's.
Do not use an executable next to a `data` directory or `.portable` marker.
For the offline configuration, use a synthetic Devin provider inside the
same network; do not reuse a credential from either working profile.

The host must advertise `final-retry-settings`, `provider-signin` and
`provider-saved-signin`. Magpie `0.1.4824` at `66ad94fc3` lacks the
first capability and rejects the package. Changing the SDK version
number or settings does not make that host compatible.

Install the complete kit directory (not just `plugin.so`):

```sh
magpie plugin sdk add "$DEVIN_KIT"
magpie plugin sdk list --json
```

Confirm `devin-inbound` `0.8.10`, then configure the Magpie chat routes
you want Desktop to use. The routes can use any configured provider.
To use Devin itself as a provider, follow the [account guide](ONBOARDING.md).
Enter the Desktop enrollment code to authenticate to the local portal.

Create a separate gateway key using a private random value already held
in `MAGPIE_GATEWAY_KEY`. Desktop gets the chat catalog that Magpie lists
for this key, including available providers, aliases and routing groups.
The add command echoes the key, so discard its output. Obtain
`DESKTOP_KEY_ID` from the ID column of the `Desktop portal` row, not from
the key itself.

```sh
printf '%s\n' "$MAGPIE_GATEWAY_KEY" |
  magpie gateway-key add 'Desktop portal' --key - >/dev/null
magpie gateway-key list
magpie gateway-key models "$DESKTOP_KEY_ID" all
MAGPIE_ADDR=127.0.0.1:3425 magpie serve --web
```

Replace `all` with exact model or group IDs to restrict that catalog.
The key's other account and group policies still apply. Keep the gateway
and web UI on loopback. Plain `magpie serve` runs only the gateway for
standalone portal launches, while `--web` (or `--web=127.0.0.1:PORT`,
`magpie web --no-open`, or the Magpie desktop app using the same private
`HOME`/`XDG_*`) exposes the **Agents** UI required to connect `devin-desktop`.
The portal sends the dedicated Magpie key for both catalog
and chat. The Desktop credential stays at the portal.
The same group can continue with another model or account using the
visible conversation and local tool results. Signed reasoning stays in
the Devin worker and is sent only when the selected account, login
generation, caller and model match the recorded origin.
The portal returns empty local status notices and profile data after validating
the Desktop credential. For a directly enrolled Desktop, `GetUserStatus`
also includes the scoped Magpie catalog used by the window's model picker.
It obtains the catalog through Magpie's ordinary models operation without
dispatching a turn. The registry launcher and CLI retain their own catalog RPCs.
Receipt `af61b471` verifies the ordinary install, stdin key creation
and that scope through the standalone portal: one listed model, no
provider dispatch for the excluded model and one successful native turn.
The separate GUI receipt is the evidence for Desktop itself.

## Prepare the private profile

Build the optional Linux AMD64 kit from the SDK workspace
with `python3 packages/devin/scripts/build.py --desktop-development --sdk
/path/to/magpie --output /path/to/new/devin`. It adds `desktop-portal`,
`prepare_desktop.py`, `devin-desktop-magpie` (installed from
`scripts/desktop_launch.py`), this guide and the optional `devin-desktop`
agent descriptor (in both the native handshake and `magpie-plugin.json`) to
the usual complete distribution. On macOS arm64 these files ship in the
standard package and the agent uses a managed profile.

1. Take the official Linux AMD64 Desktop `3.15.14` Debian package with
   SHA-256 `74a70c939d1d4f43ade7b73ceafb0bf94ac18ded3b3865367a492e4bfa041141`.
   Run `python3 prepare_desktop.py --deb /path/to/Devin-linux-x64-3.15.14.deb --output /path/to/new/profile`
   with Python 3.12 or later and `ar`. The tool checks the package before
   creating the private tree, extracts only the app, and expands the
   packaged ASAR dependencies into identical loose files. It never
   installs the package or changes the system application. The new private
   profile also records the Desktop 3.15.14 cloud-enable migration as complete.
   This preserves the explicit disabled setting through first launch and restart.
   The migration marker is the only row seeded in the private application
   storage. The prepared profile also contains an inert
   `Codeium.codeium-dev` extension descriptor. Desktop recognizes its
   identity and reads the private portal URLs while loading NLS through
   the original bootstrap. Its standard extension scanner registers the
   versioned folder on first launch. Preparation writes only the descriptor
   and requires no extension installation command.
2. For an app already extracted, `--bootstrap /path/to/resources/app/out/bootstrap-fork.js`
   keeps the legacy profile-only preparation with a localization overlay.
   The original bootstrap must hash to
   `a48dc5c297c17aa0207e0070827162483f9544360fa64f627954610f757fab27`.
   The tool replaces the one exact guard
   `if(!(process.env.VSCODE_DEV||!e)){try{globalThis._VSCODE_NLS_MESSAGES=`
   with `if(e){try{globalThis._VSCODE_NLS_MESSAGES=`. Reject a mismatch or
   multiple occurrences. The verified output hashes to
   `fd343e4fb55ff397f899ee353ccfbca26ad56076ae86354c38b0517119d9e41d`.
   The development flag otherwise prevents the release bootstrap from
   loading its own message table. Do not change the authentication
   extension, network trust or original bundle.
3. In your isolated Linux runner, use the new profile's `launch.json`:
   apply its `readOnlyBinds` in order, then its `readWriteBinds` at the
   specified absolute paths. Run the executable with the listed arguments
   and environment, from an environment that does not inherit another
   profile's paths or service sockets. The preparation tool creates private
   directories for user data, extensions, HOME, XDG config/cache/data/state
   and runtime, and temporary files. Only `--deb` emits the executable and
   read-only app mounts. With `--bootstrap`, bind the extracted app, the
   overlay over its bootstrap and the identical loose dependencies yourself.
   The tool writes these settings in `profile/User/settings.json`:

   ```json
   {
     "codeium.apiServerUrl": "http://localhost:50001",
     "codeium.inferenceApiServerUrl": "http://localhost:50001",
     "codeiumDev.website": "http://localhost:3001",
     "telemetry.telemetryLevel": "off",
     "update.mode": "none",
     "extensions.autoCheckUpdates": false,
     "devin.acp.enabledAgents": { "devin-cli": true, "devin-cloud": false }
   }
   ```

   Use the arguments from the prepared manifest. Debian package preparation
   starts with only the standard profile arguments. Previously prepared
   `--extensionDevelopmentPath` profiles still work. Legacy
   preparation uses `--extensionEnvironment={"VSCODE_DEV":"1"}` with the
   corresponding overlay. The tested namespace allowed only loopback.
4. With Magpie listening on the address above, start the portal in another
   terminal in the same isolated network:

   ```sh
   "$DEVIN_KIT/desktop-portal" --listen 127.0.0.1:50001 \
     --web-listen 127.0.0.1:3001 --gateway http://127.0.0.1:3425
   ```

   Provide the scoped `MAGPIE_GATEWAY_KEY`, an independent random
   `MAGPIE_DEVIN_DESKTOP_KEY` of at least 24 characters and
   `MAGPIE_DEVIN_DESKTOP_LOGIN_CODE` (`ott$` followed by 64 random
   hexadecimal digits) in the portal's environment only. The portal
   must answer `GET /api/healthz` on both ports before you open Desktop.
   In Desktop's manual token form enter the single-use **local** code,
   not a vendor credential. The model picker should show the chat catalog
   returned by Magpie's `/v1/models` for the portal key. It uses Magpie's
   display label so routes with the same model name can show their providers
   or group. The selected model ID is sent to Magpie unchanged.

### macOS Apple Silicon (`darwin/arm64`) existing profile

The macOS arm64 integration was checked with Magpie SDK 1.25 and signed
Devin Desktop Stable 3.15.14 at `/Applications/Devin.app`. It preserves the
existing Devin Local chat identifier, workspace and history in the registry
fixture. Choosing a Magpie group in the existing chat's standard model
picker and completing a turn through it remain unverified.

The [documented local ACP registry](https://docs.devin.ai/desktop/acp.md#local-registry-config)
selects the packaged launcher for the existing `devin-cli` identity. The
launcher starts the signed bundled executable with the inherited session
directories and an independent loopback key. Magpie's gateway key stays
in the launcher environment and scopes the catalog returned by the portal.
Desktop classifies `devin-cli` as Devin Local and filters its model picker
against the signed-in Desktop account catalog. In the signed-in fixture this
removed the Magpie group before a turn could be sent. That Desktop catalog
comes from the app's own account status, independently of the CLI credential file.

An existing standalone Devin `credentials.toml` is moved to a private
backup directory beside it while the local agent uses the loopback portal.
A separate lease process restores the file after the final agent exits, even
if its launcher was terminated. Disconnect restores the prior local registry
entry, revokes the Magpie key and recovers a parked file once no agent holds
it. A newer sign-in and the original backup both remain available if they
conflict. If the binding is active, use **Agents → Devin Desktop →
Disconnect** in Magpie and reopen Desktop for the restored registry to
take effect.
If Magpie reports that local sign-in still needs recovery, the backup is
`.magpie-desktop-signin/credentials.toml` under Devin's data directory.
The packaged `desktop-portal --magpie-mode desktop-signin-recover` retries the
checked restore using the same home and data directory as the original launch.

For a manual private fixture or an older Desktop SDK distribution, prepare
and open the profile as follows.

1. Point `prepare_desktop.py` directly at an unmodified signed bundle such as
   `/Applications/Devin.app` and choose a short private output directory so
   Electron IPC sockets and language-server pipes stay within macOS's 104-byte
   Unix domain socket `sun_path` limit:

   ```sh
   python3 prepare_desktop.py --app /Applications/Devin.app --managed --output /tmp/mp-devin
   ```

   Preparation keeps the `.app` bundle, code signature and `out/bootstrap-fork.js`
   unmodified. It checks the original NLS guard, records the bundle identity,
   version, commit and bootstrap SHA-256 in `launch.json`, writes the pinned
   inert `Codeium.codeium-dev` descriptor inside the private `extensions`
   folder, seeds `devin.acp.devinCloudForceEnableMigrationComplete` in
   `profile/User/globalStorage/state.vscdb`, and disables `devin-cloud` and
   `devin.acp.remoteHosts.*` in `profile/User/settings.json`.
2. Put the directory containing `devin-desktop-magpie` on `PATH` for both the
   private Magpie UI and the shell that runs `magpie devin-desktop run`.
   Open the private Magpie UI (such as
   `magpie serve --web`, `magpie web --no-open`, or the Magpie desktop app on
   the same private `HOME`/`XDG_*`), open **Agents**, expand **Not set up**
   (**Show all N agents** or **Show N more** when collapsed), and turn on the
   **Connect Devin Desktop to magpie** switch. Optionally check the injected
   environment with `magpie devin-desktop env` (prints `active=1`,
   `MAGPIE_DEVIN_GATEWAY_URL=...`, and `model=` when connected, and produces no
   output when disconnected), then launch with
   `magpie devin-desktop run --launch /tmp/mp-devin/launch.json`. Pass the same
   private `HOME`/`XDG_*` and any non-default `MAGPIE_ADDR` (or `--gateway` on
   `run`), and provide `MAGPIE_GATEWAY_KEY` and `MAGPIE_DEVIN_DESKTOP_KEY` in
   the supervisor environment or mode-0600 `launcher.json`. The
   supervisor launches the signed bundle executable directly with
   `--user-data-dir`, `--extensions-dir`, `--shared-data-dir`,
   `--crash-reporter-directory`, `--force-disable-user-env`, `--disable-updates`,
   `--disable-telemetry`, `--disable-crash-reporter` and `--no-proxy-server`,
   inside a stripped environment with private `XDG_*`, `TMPDIR` and working
   directory. Normal launches set the Desktop child's `HOME` to the macOS
   account home resolved by UID for Keychain discovery. The caller's `HOME`,
   login-shell variables and host proxy variables are excluded.
3. Normal relaunch keeps Electron persistent secret storage enabled. Encrypted
   session entries stay in `<output>/profile/User/globalStorage/state.vscdb`,
   encrypted using the active macOS account's login Keychain. Use a dedicated
   macOS user when the Keychain and the account home must also be isolated.
   On pinned Darwin 3.15.14, `--managed` installs the local enrollment helper
   before Desktop builds its extension registry. For a fresh profile without
   an explicit code, the launcher gives the helper a one-time request to
   register with the loopback portal. The helper invokes Devin's existing
   token command, which saves the session in Devin's own secret storage.
   The launcher clears the request and its result on exit and retains the
   extension files for the registry. The signed 3.15.14 GUI opened Agents as
   Magpie Local without a code prompt in the offline v14 macOS guest. It used
   the scoped Magpie catalog, read a local fixture file, resumed the same chat
   after restart and canceled an active stream at the synthetic provider.
   An explicit `MAGPIE_DEVIN_DESKTOP_LOGIN_CODE` selects manual enrollment.
   Other Darwin builds and one-shot `--inmemory-secretstorage` smoke runs
   require an explicit local code.
4. macOS network isolation and runtime boundaries:
   - macOS lacks unprivileged Linux network namespaces (`bwrap --unshare-net`).
     By default the launcher strips proxy environment variables and passes
     `--no-proxy-server`. Passing `--deny-proxy 127.0.0.1:<port>` routes
     proxy-aware clients through a local loopback deny-proxy with
     `127.0.0.1;localhost;[::1]` bypass, providing an advisory user-space guard
     without kernel-level socket blocking.
   - AppKit and `CFPreferences` resolve the account home through
     `getpwuid`/`NSHomeDirectory()`, so macOS may still write window metadata
     under `~/Library/Preferences/com.exafunction.windsurf.plist` or
     `Saved Application State`.
   - Automatic local enrollment invokes Devin inside the prepared profile.
     LaunchServices continues to route system `devin://` and `windsurf://` URLs
     to the registered bundle.
   - Upgrading or replacing `/Applications/Devin.app` changes the recorded bundle
     version, commit or bootstrap SHA-256 and causes the launcher to fail closed
     until the profile is re-prepared.
   - The verified run used a disposable macOS GUI user and a synthetic
     provider. The working account and the vendor enrollment flow were
     outside that run.

## Launch from Magpie

After installing the optional Desktop devkit (`magpie plugin sdk add "$DEVIN_KIT"`),
add `$DEVIN_KIT` to the `PATH` that starts the private Magpie UI and to the
invoking shell's `PATH` for `magpie devin-desktop run`. The UI uses its
`PATH` for **Agents** detection and the CLI uses the invoking shell's `PATH`
to start the same supervisor. If you symlink the supervisor into
`$HOME/.local/bin`, put that directory on both paths. The supervisor resolves
its sibling `desktop-portal` binary. If you copy the supervisor elsewhere,
supply `--portal` or `MAGPIE_DEVIN_DESKTOP_PORTAL`.

With the private Magpie UI running on loopback (`magpie serve --web`,
`magpie serve --web=127.0.0.1:PORT`, `magpie web --no-open`, or the Magpie
desktop app using the same private `HOME`/`XDG_*`), open **Agents**, expand
**Not set up** (**Show all N agents** or **Show N more** when collapsed), and turn on the
**Connect Devin Desktop to magpie** switch. Optionally run
`magpie devin-desktop env` with the same private `HOME`/`XDG_*` and any
non-default `MAGPIE_ADDR` to check the injected launch variables (it prints
`active=1`, `MAGPIE_DEVIN_GATEWAY_URL=...`, and `model=` when connected, and
produces no output when disconnected), then start the prepared profile with the
same private `HOME`/`XDG_*` and any non-default `MAGPIE_ADDR` (or `--gateway`):

```sh
PATH="$DEVIN_KIT:$PATH" magpie devin-desktop run --launch /path/to/new/profile/launch.json
```

The `devin-desktop` agent declares no model field, keeps `devin-native`
unchanged, and passes only the loopback Magpie gateway origin in
`MAGPIE_DEVIN_GATEWAY_URL` (derived from `MAGPIE_ADDR` or Magpie Settings'
saved port). Provide `MAGPIE_GATEWAY_KEY`, `MAGPIE_DEVIN_DESKTOP_KEY`, and the
optional first-launch `MAGPIE_DEVIN_DESKTOP_LOGIN_CODE` only in the supervisor
environment or in `launcher.json`
(`$XDG_CONFIG_HOME/devin-desktop-magpie/launcher.json` or
`$HOME/.config/devin-desktop-magpie/launcher.json`). Neither credential nor the
enrollment code is forwarded to Desktop's arguments, environment, or launcher
logs. The managed macOS development profile has a verified launcher path
for local enrollment. Agents → Connect still requires a prepared private
profile and launcher configuration. Profile preparation and launch leave
the signed application bundle unchanged.

## Open a local session

After enrollment, send from **Local**. Quit Desktop normally. On the next
start, if it lands in the IDE, use the Command Palette's **New Agent Window**
command and open the prior session from **Recent**. A new agent window is
not a new chat session. The acceptance fixture clicked the previous title,
verified the previous user and assistant messages, sent a second prompt
and used **Stop Devin** to cancel a third call.

To restart the whole setup, quit Desktop and stop the portal and Magpie.
Restart Magpie with the same private data directory, selected account and
gateway key. Start the portal on the same API address with the same
`MAGPIE_DEVIN_DESKTOP_KEY` and `MAGPIE_GATEWAY_KEY`. Do not set
`MAGPIE_DEVIN_DESKTOP_LOGIN_CODE` or pass `--web-listen` for an already
enrolled profile. Then reuse the same Desktop launch manifest and profile.
The whole-stack restart preserved the signed conversation and rejected an
attempt to reuse the old enrollment code. In the manifest-based run, both
Desktop processes used the seven private environment paths and the
recorder retained 50 pairs across the two portal processes. See
`publishedLinuxControls.developmentProfile.fullRestart` in the source lock.

The same full run passed with the unmodified executable from the
development kit. The recorder was a separate loopback process, and the
local registration reply kept the exact configured API address. The
receipt records 50 pairs, four native dispatches, signed continuation,
and provider cancellation. This removes the test-time portal build
from the working path; the Desktop still needs the pinned NLS overlay.
See `publishedLinuxControls.developmentProfile.unmodifiedPortalRecorder`.

The earlier Desktop-only restart had two distinct Desktop process IDs,
a clean first exit, three provider dispatches and an observed upstream cancel. The provider
received no portal credential. Thirty-nine attempted connections were
denied by the private proxy. The fixture intentionally leaves vendor
analytics, profiles, token migration and cloud endpoints unimplemented.
Do not treat this as stock Desktop, macOS or live-provider acceptance.
The unchanged control and the full receipt are pinned in
[`source-lock.json`](source-lock.json).

The published Stable build's `system.json` enterprise sign-in policy is
not an API endpoint override. The pinned auth extension sends the browser
to the policy's enterprise portal, but the subsequent code exchange and
account RPCs still select the official API. The policy also declines legacy
sign-in before `RegisterUser`. This was verified by replaying the exact
resolver and auth methods with a synthetic transport, without changing
system policy. The resolver does have a separate branch for Secure builds;
no published Secure build or enrollment cassette was verified.

The separately pinned macOS Stable `3.14.30833` and Next `3.14.31833`
auth functions chose official registration and exchange hosts with both
local portal settings present. The development flag allowed an API
override, but both macOS startup files retain the NLS guard. This was a
source-only check with a fake transport, not a macOS sign-in. The Linux
overlay is not interchangeable with those startup files.

An isolated Desktop RPC fixture also used the same portal, Magpie and
native SDK binaries with both paid windows exhausted on both accounts.
A paid model produced one Connect quota terminal and no provider POST.
A free model reached the same account after the typed one-second wait,
or the next account immediately when the first reset was 42 seconds away.
Both responses completed with Usage 7/3; the intermediate error was not
sent to the client. Receipt `9cc515ee` is an HTTP fixture, not a vendor
or new GUI recording.

Separately, the pinned Nexus recorder stored two synthetic Connect
conversations: first turn and resumed turn. Both recorded responses have
four data frames and one successful terminal. Its unary protobuf name
reader rejected the other eleven exchanges; a separate fixture saved the
exact unary body pairs.

A subsequent loopback proxy recorded 48 pairs from the isolated Desktop
run itself, including the GUI enrollment (200), the test driver's replay
(401), gzip catalog calls, and all three chat streams. The two completed
turns ended with a successful Connect terminal; the canceled turn did not.
Both historical and local chat requests use sampling values 400/40; the
resumed local request carries the assistant history marker in field 22.
The historical cassettes contain no first-time registration or exchange,
so they cannot prove vendor enrollment parity. These captures used only
synthetic local credentials, which remain private in the protobuf bodies;
authorization headers were not archived. This is not a fresh vendor capture
or verification of unchanged Desktop.

The local portal answers the exact empty unary `ApiServerService/Ping`
used for liveness. It accepts either both Connect headers or neither, and
returns empty `application/proto` before account or gateway dispatch.
Remote/forwarded requests, wrong method or encoding, and nonempty bodies
are still refused. The earlier GUI receipt has three Ping 404s; the
follow-up binary check, with two private HTTP pairs, proves only this RPC.
It does not change how an unchanged Desktop chooses its sign-in endpoint.

The local Desktop route validates but does not forward its trajectory
reference when Magpie routes to the native Devin provider. Conversation
identity and history remain intact; a force-billable reference still fails
before dispatch. The ordinary Devin protocol is unchanged.

An additional run verified a client-side `read` call. The synthetic
provider emitted a fragmented tool call for a file in the private
workspace. Desktop returned the file's random marker in the next request
with the same tool ID; the file was unchanged and the final answer
appeared in the UI. Both Connect responses had successful terminal frames.
The portal never opened the file or ran an agent.

The complete native-provider path was then exercised in a fresh Linux
Desktop `3.15.14` development profile with Magpie `013dd0511` and
SDK `0.8.4`. It enrolled locally, opened a catalog restricted to the
selected model, executed the client-side `read`, quit and resumed the same
session in a second process, and stopped a fourth dispatch at the native
provider's socket. The two boundaries recorded the agreed tool call and
result, history, and input/output/cache counters `17/0/0/0`. The SDK and
portal stayed on loopback; the fixture denied 40 external connection
attempts. This verification used the documented NLS overlay and a
synthetic provider. It does not establish unchanged-client enrollment.

A follow-up on Magpie `b561e9455` used the same published Desktop and
isolated profile. The synthetic provider returned answer text, then
`final_answer` and explicit Usage `17/2/0/0`, with an empty Connect end
instead of a native stop. Canonical Chat completed the turn and
preserved the token counts without recording a vendor stop or granting
signed-history authority. The loopback recorder verified the provider
and GUI replies, reopening the same session, and cancellation. The
verified GUI capture is `874ab43136e8`; the candidate Linux development
kit is `59f5f10d3bdb`. That run did not exercise signed continuation
or enrollment from an unchanged Desktop profile.

A separate run on the same host and isolated profile exercised sealed
assistant history. The first response delivered the reasoning once, with
its exact signature and format. After Desktop restarted, it sent the
same signed history with its public model alias. In that run the SDK
required its own executor and the selected account, generation, caller
and admitted model to match the earlier origin. It restored the verified
native model UID, preserving the signed fields without forwarding the
local alias, trajectory or portal credential. When Desktop explicitly
selects a different public model ID, only visible text and tools from
replies tagged with the previous model follow it. In that run signed
history for the selected or an unspecified model required the original
executor and its origin check. The restarted turn produced the exact native reply;
Stop Devin reached the provider. See GUI receipt `9943fa49de0b` and
Linux development kit `02c682559ffb`. This proves a development
configuration using a synthetic provider, not integration with a live
vendor or enrollment from an unchanged installation.
