# WorkBuddy Native SDK Plugin

Standalone native Magpie SDK plugin providing Tencent **WorkBuddy** (`workbuddy`, China `copilot.tencent.com`) and **WorkBuddy AI** (`workbuddy-ai`, International `www.workbuddy.ai`).

## Capabilities

Version `0.1.3` distinguishes repeated browser checks without a sign-in
confirmation from a timeout fetching the confirmed account's details.

- **Providers**:
  - `workbuddy` (China): Chat Completions (`/v2/chat/completions`), native Anthropic Messages for Claude models (`/v1/messages`), daily check-in (`account.checkin`), and switches `free_only` / `hide_dsh`.
  - `workbuddy-ai` (International): Chat Completions (`/v2/chat/completions`), growth/activity telemetry (`/v2/report`), and switches `ai_free_only` / `ai_hide_dsh`.
- **Authentication**: Browser OAuth polling (including enterprise/education account resolution and WeCom-compatible app version), WorkBuddy desktop `.info` session reading, API keys, saved sign-in import, and singleflight rotating token refresh.
- **Usage & Quotas**: Credit summary split (`Credits`, `Extra credits`, `Total credits`), prepaid balance windows, enterprise usage fallback, free-model credit exclusion (`notModels`), and C33-compliant 24h free-token window tracking across `usage.jsonl` and `routing/` traces for `deepseek-v4.1-flash` and `deepseek-v4.1-flash-sg`.
- Version `0.1.2` targets SDK API `1.22` (native ABI `1`). A WorkBuddy AI OAuth chat quota refusal with a confirmed reset is reported before acceptance. Both Flash aliases share the refusal for the selected account generation; Usage shows its reset without inventing a token count. Account-scoped WorkBuddy AI Usage reads carry `stateCheck` for `quota.flash-pool` (including version `"0"` before the first refusal) and defer closed if that state cannot be read, so Magpie rejects stale publication and withdraws cached Usage or routing readings when a Flash refusal advances that state.
- With **Free models only** enabled, WorkBuddy does not send an inference request if the model is not listed as free or its catalog cannot be read. The SDK lets Magpie try another eligible group member; if none is available the host returns 429. Errors after an inference request is sent keep their existing behavior.

## Build & Test

Run via the workspace scripts on the build host (`usbox`) with isolated HOME/XDG and offline Go caches:

```bash
python3 -I scripts/check.py workbuddy --race --sdk /path/to/magpie
python3 -I packages/workbuddy/scripts/build.py --output /tmp/workbuddy-dist --sdk /path/to/magpie
```

## Provenance & Notes

- See `docs/SOURCES.md` and `docs/source-lock.json` for exact donor versions and file hashes.
- See `docs/REFUSED.md` for details on WorkBuddy `11128` channel prompt refusals.
