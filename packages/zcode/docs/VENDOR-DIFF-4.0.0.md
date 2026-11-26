# ZCode 4.0.0 / CLI 0.18.0 and Community 0.1.70 comparison

## Inputs

- Official source: `fec975905a2abd4c07e35c40d51fa097a2258ec9` (Desktop
  3.18.2 / CLI 0.17.1) to `a4b4445141eb7d3b3e99eada9292775383bfc44e`
  (Desktop 4.0.0 / CLI 0.18.0, tree `c8a7d55a4a12b894795ffffda85db30172236d0b`).
  The full change inventory is 2,209 paths. The contract review follows
  the changed source through the provider, native control and history
  consumers rather than assuming every Desktop or CLI subsystem is a
  plugin dependency.
- Community: ZCode from `fdbf261b7d01d1c908220029473d671cc420cab7`
  (0.1.69) through `64de54867ff027fa8224f5ecca2c2336d47d3b6b`
  (0.1.70) and test-only `bf0258a585134980e1a19348c71b8d1a91bf5cc3`.
  Observed main `6534218bc3b759023d53193a89f268dd67d05031`, ZCode tree
  `f5d3fa724b13f1dd5f7500ede458f5ce21c55bf0`. All four changed package
  files were compared. The latest commit gates the second round of
  test requests, not production behavior.

## Contract dispositions

| Surface | Reference behavior and SDK decision |
| --- | --- |
| Browser OAuth | Community requires the selected paid site's access token at `ready`. The SDK already does so and still proves Start entitlement separately. Official `cli-oauth.ts` and `auth-login.ts` surface numeric `3004` independently of HTTP status. The SDK now ends the flow on that typed code; ordinary throttling, other transient HTTP statuses and string codes keep their previous handling. The existing `server_time` correction stays in place. |
| Account ownership and PAT | Desktop/CLI coordinate encrypted credential generations and use their own protected store. SDK consent and publication remain in Magpie's selected-account CAS and import paths; Desktop-follow is not a transferable credential. The official model runner can budget no-response PAT transport failures. The SDK does not retry an issuance POST with uncertain effects inside its auth action. |
| Public catalog | `zcode-builtin-download.ts` and `zcode-builtin-remote-synchronizer.ts` skip the unchanged CDN URL and redownload it at least hourly. SDK lookups use one bounded, in-memory public-release slot for the selected account generation; they still ask for the current URL and perform live entitlement checks on every request. No background scheduler or copy of Desktop's persisted release store. Catalog rules themselves did not change in the checked official range. |
| Inference | The SDK serves Anthropic Messages. Code-shape guard was already ported; signed and opaque Messages data remain passthrough. OpenAI Responses encrypted-reasoning projection, CLI-local tool execution and compact/model preflight are owned by the CLI or the gateway, not by this adapter. Retry/admission stays with request policy; no publish or replay of ambiguous output. |
| Native V4 | Both official versions use physical wire version 3 with complete or CRC32-fragmented logical frames. The adapter now handles both on its single owned stdio subscription. A cold session may reverse-request runtime preferences; `-32601` has a documented fallback. CLI 0.18 adds per-turn `session/readReplyLanguage`; the SDK answers null for the owned session. It also forwards an explicit model-supported `reasoningLevel`. Observed running background work blocks one-shot success and process closure; the donor can retain `resultPending` indefinitely, so tracking receipt delivery is separate. Other interactions remain fail-closed. |
| CLI SQLite | The new DWF parent index does not change the tables or sequence used by the rooted reader. The official index no longer retains unused tool/reasoning bodies; SDK list and summary read message facts and only fetch parts for a fallback title. Official model-only output continuations and explicitly hidden inherited records are omitted from visible transcript, not from the original DB or CLI resume. |
| Community Start concurrency | The additional donor commit is test-only; the SDK keeps its own host-controlled retries and queue/window fences. Its existing concurrency tests exercise a different retry authority, so the donor test's exact number of local re-asks is not copied. |
| Rest of Desktop/CLI | UI, packaging, telemetry, remote workspace, extension/reconnect/tool hosts and draft-model migration are not additional provider endpoints. The SDK does not take ownership of those side effects by adopting their protocol reader changes. |

## Direct outbound Messages

`provider.execute` sends HTTP directly to the selected Global, mainland or
Start Messages endpoint; none of these destinations changed in 4.0.0.
Paid Messages keep the selected key/PAT in Bearer and API-key headers,
with organization/project only for a selected organization account. Start
uses the selected session token as Bearer only. Caller credentials and
device headers are not forwarded. Optional official endpoint rewrites to
Ultra have separate configuration and credential authority and are not
enabled by this change.

Desktop 4.0.0 selects the model request version through
`desktopRuntimeEnv.ts` and `model-config.ts`. The SDK applies it only to
ordinary Messages, with the unchanged Anthropic SDK version and source,
release, OS and locale headers derived from its own environment. It does
not report an invented timezone or device ID. OAuth, PAT issuance, usage,
billing, discovery, MCP and special lanes retain their existing profile.

The official Anthropic compatibility adapter already preserves in-history
system messages: a single plain text block becomes a string, but a cached
block stays an array. This was previously rejected by the SDK. Its error
adapter also recognizes the exact `[NNNN][` prefix on errors without a
structured code. The SDK now retains that code on sanitized SSE errors
without promoting a message into retry evidence or replaying a partial turn.
The official 4.0.0 code-shape guard was applied earlier. Signed thinking
blocks remain intact. The upstream project-token retry applies before
inference, not to an ambiguous POST.

## Verification boundary

Regression doors are typed expiry on multiple HTTP statuses, owned reverse
frames through SDK process callbacks, background-work projection, warm/cold
catalog and live entitlement, and a separate SQLite WAL writer exercising
visible transcript and large-tool list/summary. These are local,
deterministic checks without protected credentials or vendor traffic.

An offline loopback smoke with the shipped CLI 0.18.0 bundle covers native
session persistence, cold subscription, the preference reads, and its first
successful text turn. The SDK regression replays the captured complete frames;
fragmentation and overflow recovery are covered with deterministic fixtures.
This does not exercise background result delivery,
unrestricted V4 interactions, live vendor identity/header behavior or macOS
installation. Direct HTTP tests use the private Magpie gateway and a
loopback vendor to check Start credentials, paid JSON and SSE, exact
outbound headers/system content and saved Usage. They do not establish
acceptance by live Z.AI.
