# CodeArts

Standalone native providers for Huawei Cloud CodeArts (`codearts`) and
OfficeAce / AgentArts (`officeace`). Implements OAuth PKCE + DPoP loopback sign-in
(mainland China and international stations), saved-signin import, STS token
refresh, `SDK-HMAC-SHA256` and OfficeAce `V11-HMAC-SHA256` signing, live catalog
discovery, C33 `:benefit` quota isolation and same-day stale balance tracking,
tool-name shortening/restoration, SSE peeking/folding, per-account concurrency
gating, usage reporting, and daily check-in (`account.checkin`). Uses the public
Magpie SDK; no community plugin, Bun, or Node runtime is required.

From the workspace root on regular `usbox`:

```sh
python3 -I scripts/check.py codearts --sdk /path/to/magpie --race
python3 -I scripts/build.py codearts --output /tmp/plugins --sdk /path/to/magpie
```

Version `0.1.1` targets SDK API `1.22` (`provider-signin`,
`provider-saved-signin`, `request-policy`, `request-handoff`, `module-rpc`,
native ABI `1`). The plugin persists the selected account's exhausted
benefit pool with the current Usage revision. This lets eligible automatic
models resume on the paid lane after a host restart. Strict benefit aliases
keep their own admission check. Local benefit admission rejections before the first POST
can advance an already eligible group; this does not permit retrying a
rejected benefit POST as paid.

A mainland Usage result that read this state and has no state change
carries the version it read. The host checks that version when accepting
the result, including version zero before the first state record exists.

See [source provenance](docs/SOURCES.md) and [source lock](docs/source-lock.json)
for exact donor revisions and file hashes.
