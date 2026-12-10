# ZCode

One native package with the ZCode provider, controller, agent profile, a provider
control panel and rooted CLI history. The default artifact is **0.16.14**,
public SDK minimum **1.20**, native ABI **1**. Open **Providers → ZCode native**
to see available quota resets and set automatic use for each reset type. SQLite and runtime behavior are
preserved from the independently reviewed standalone source. The provider
sends Messages directly to Z.AI; it does not launch ZCode Desktop or CLI.
The SDK prepares the Messages body for the selected ZCode model, including the
wire model used by Trial and paid lane aliases. Replayed assistant tool calls
with repeated argument keys keep their original arguments as text inside the
tool input object and retain the recorded tool result. Other parts of the
request use strict JSON validation.

From the monorepo root, in the isolated offline environment on regular usbox:

```sh
python3 -I scripts/build.py zcode --output /tmp/plugin-builds --sdk /path/to/magpie
python3 -I scripts/check.py zcode --race --sdk /path/to/magpie
```

The package builder can also run directly:

```sh
python3 -I packages/zcode/scripts/build.py --output /tmp/zcode-package --sdk /path/to/magpie
```

`--sdk` is optional when `MAGPIE_SDK_SOURCE` is set or the host checkout is
adjacent to this workspace. Go 1.26.8, a C compiler, TypeScript and Bun are
existing build tools; no dependency download is needed. Builds use a temporary
modfile. The root dispatcher appends `zcode` to its output parent, producing
`/tmp/plugin-builds/zcode/magpie-plugin.json`. The direct package builder
writes installable members directly inside its `--output` directory and
refuses a nonempty destination. Runtime
uses the native library and static assets, without an SDK checkout or Bun.

For an optional release archive, the direct builder also accepts
`--archive /tmp/zcode-archives`; this writes the platform ZIP and checksums
outside the installable directory.

The provider-only **0.7.12** composition remains explicit: add `--headless`
and use a separate output directory. Both current compositions require
SDK **1.20** for confirmed check-in pauses, `request-handoff` for local
queue exhaustion and `request-inference-transport-handoff` for an unpublished
inference reply. The host must carry that last capability: its manifest
contract check refuses a capability it does not know, so on a host built
without it the plugin does not load. The handoff also needs the host side
that accepts both handoff codes; a host without it still loads the plugin
and answers an interrupted reply with today's HTTP 409. TransmuteLabs/magpie
`ce4ed2bb3` carries both; the release workflow builds this package against
it. Update Magpie to a host that carries both before installing either
composition. Historical receipts describe their original SDK floors.

The full composition also requires `provider-signin` and `provider-saved-signin`.
Use **Providers → Add → Subscriptions** for browser or GLM Coding Plan API
key sign-in. The account controls there include selected sign-in and sign-out.
Eligible saved subscriptions move through Magpie's `auth import` and
`auth transfer` commands on an existing SDK 1.20 host. Desktop-follow
subscriptions stay with Community until a separately authorized replacement
is verified. A Desktop-follow record is not a standalone credential and
cannot produce a transfer ticket.
[Saved sign-in reference](docs/REFERENCE.md#provider-panel-and-subscription-sign-in)

The host owns ordinary Messages transport retry admission, bounded waits and
sibling selection. The adapter supplies actual bounded response facts and
separate evidence for whole-execution refusals. Queue admission, Off-Peak
polling and durable financial journals retain their existing owners.
[Policy plan](docs/REQUEST-POLICY-PLAN.md) records scope and verification.

The ordinary paid Messages path publishes nothing before the first output
frame: acceptance, response headers, usage and the frames without output are
held. While that hold is intact and the host grants `inferenceHandoff`
(capability `request-inference-transport-handoff`), the reply is handed to
the host's next eligible selection, and the first operation stays uncertain
in the journal and is never replayed. That covers any failure of the paid
dispatch before the reply is opened: a transport failure (a marked timeout as
`inference_unpublished_timeout`, every other failure as
`inference_unpublished_interrupted`) or a failed recovery of a refusal the
vendor answered. It also covers a stream that fails or ends before
`message_stop`, and an unreadable, invalid or incomplete JSON reply. A
complete reply read or restored past the body limit without a read error is
not handed off, because the same selection would return it again. Once an
output frame was relayed, or the held frames grew past one relay frame limit,
the reply is published and stays uncertain with no handoff. The hold has no
timer of its own: while the plugin publishes nothing, the gateway keeps a
streaming request alive and alone decides when a silent attempt ends. The
paid replay after a definitive unused gift refusal holds the same way. The
Start and gift legs still publish their acceptance before the reply and keep
their existing errors; ticket, card and Off-Peak lanes are unchanged.

When no eligible selection is left, the client gets the gateway's own error:
HTTP 502 for an interrupted reply, with the message "Selected route's reply
ended before any output was relayed", and HTTP 504 for a marked timeout, with
"Selected route timed out waiting for inference" (no fixture case has
produced the 504 yet). Both carry `X-Should-Retry: false`, and the body uses
the client protocol's ordinary error shape, such as
`{"error":{"type":"api_error","code":null,"message":"…","param":null}}` for
OpenAI Responses.

Usage observed on a handed-off reply is dropped with the held events: the
request id, the input tokens of `message_start` and the response-header
usage. The host records no quota window for that reply.

The full package also adopts existing API1.10 source resume and foreground
AgentProcess control. Its provider panel exposes one confirmed CLI input and a matching
stop through selected-account bindings. Workspace configuration, durable
uncertainty and synthetic verification limits are in
[Native foreground](docs/NATIVE-FOREGROUND.md). This starts an owned CLI child;
desktop attachment is not claimed.

- `src/`: unchanged Go module identity, runtime, commands and Go testdata.
- `web/`: active browser sources; `tests/`: verification entry points.
- [Detailed reference](docs/REFERENCE.md), [sources](docs/SOURCES.md) and
  [source lock](docs/source-lock.json).
- [Desktop 4.0.0 / CLI 0.18.0 delta](docs/VENDOR-DIFF-4.0.0.md): ports,
  preserved contracts, and remaining compatibility checks.
- [Relocation and verification](docs/migration/RELOCATION.md); historical
  plans/receipts in [docs/history](docs/history/README.md).

Historical evidence is retained as evidence of its named snapshots, not a new
workspace verification claim. No live account, vendor or installed app is
needed for the unit/browser checks.
