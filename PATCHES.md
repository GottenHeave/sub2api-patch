# Patchset

Last manually checked release: `v0.2.11-patch.2` on 2026-10-01. That review
checked CI, publication and local Codex API passthrough tests, not a live
Codex/OpenAI session or a deployed instance. Automation
continues selecting CI-eligible upstream commits; this page is a manual
snapshot and does not need updating for every automated release.

The patch series was prepared against upstream `v0.2.2`. That is its authoring
base, not a version pin for future syncs or a claim about the latest release.

## Patch inventory

Sizes below were counted on 2026-09-09 from the stored `patches/cur/*.patch`
files using `git apply --numstat`. They include tests; `+` and `-` are added
and deleted lines. Paths are relative to upstream, with backend paths under
`backend/internal/`. File counts are per patch, so shared files appear in
more than one row. This table is maintained manually, not enforced by CI.
Rows 5, 6, and 12-16 were updated on 2026-09-19.
Rows 9 and 15 were refreshed on 2026-09-21.
Row 17 was added on 2026-09-21.
Row 17 was refreshed on 2026-10-23 to reuse upstream's shared quota eligibility.
Row 18 was added on 2026-09-21.
The early new-model import was removed on 2026-09-23 after upstream included it.
Row 19 was added on 2026-10-01.
Row 20 was added on 2026-10-05 against Codex API 592d61325adf.
Row 20 was updated on 2026-10-19 for live SSE first-token and WS per-turn timing.
Row 21 was added on 2026-10-05 to retain Realtime session inspection.
Row 22 was added on 2026-10-05 to retain WebSocket handshake error bodies.
Row 23 was added on 2026-10-19 for connection-local large-request HTTP bridging.
Row 24 was added on 2026-11-06 for Codex API subscription quota in account usage.
Row 25 was added on 2026-11-17 as a temporary GPT-6.2 Sol/Astra import.
Rows 28 and 29 were added on 2026-12-26.
Rows 30 to 35 were added on 2026-12-30.

| Patch | Purpose | Affected scope | Files | Diff |
| --- | --- | --- | ---: | ---: |
| 1: Docker publication | Publish application images for `dev` pushes; stripped from generated release branches with all other workflows | `.github/workflows/docker-ghcr.yml` | 1 | +49 / -0 |
| 2: pnpm cache | Mount the pnpm store cache in the frontend build stage | `Dockerfile` | 1 | +1 / -1 |
| 3: Cached-token compatibility | Accept singular `input_token_details.cached_tokens` alongside the plural field | `service/openai_gateway_response_handling.go` and usage test | 2 | +20 / -0 |
| 4: Endpoint scheduling | Share model-aware account selection for STT and Realtime REST, accepting API-key and OAuth accounts | `service/openai_account_scheduler.go`, `openai_gateway_scheduling.go` | 2 | +121 / -2 |
| 5: STT service | Parse and forward transcription requests, map models, retry/fail over, redact diagnostics, and record zero-cost usage | `service/openai_audio_transcriptions*`, scheduler, model rate limits, usage logging | 5 | +1778 / -5 |
| 6: STT routes | Expose `/v1/audio/transcriptions` and `/transcribe`, with body limits and handler dispatch | `handler/openai_audio_transcriptions*`, `server/routes/gateway.go` and route coverage test | 4 | +1023 / -4 |
| 7: Realtime WebSocket | Relay sessions and translations, preserve caller model aliases and protocol headers, support OAuth call sideband, retain Grok routing | Gateway handler, routes, scheduler, `service/openai_ws_*`, relay tests | 16 | +923 / -102 |
| 8: Realtime REST | Forward sessions, client secrets, calls and translations; map models before scheduling, retry/fail over, bind calls to accounts | `handler/endpoint.go`, `handler/openai_realtime_calls*`, `service/openai_realtime_calls*`, routes and tests | 8 | +1742 / -1 |
| 9: Realtime moderation | Extract Realtime text/images for moderation and security audit, including Live requests | `handler/openai_live*`, `securityaudit/*`, `service/content_moderation*` | 7 | +254 / -1 |
| 10: REST moderation hook | Use the shared Realtime moderation protocol in the REST handler | `handler/openai_realtime_calls.go` | 1 | +1 / -1 |
| 11: Caller prompts | Preserve non-empty system or developer prompts in transformed, raw passthrough and Responses-shaped requests | `service/openai_codex_transform.go`, gateway forward/passthrough/request-body helpers and prompt tests | 5 | +313 / -14 |
| 12: Outbound instruction text | Remove product tags, deduplicate by instruction text, and use `namespace__pi` for the reserved Python tool alias | Codex transforms, tool names, Messages bridge/todo guidance, and tests | 13 | +140 / -52 |
| 13: Turn-state ownership | Scope cached state to resolved credentials and strip known foreign echoes using actual delivered headers | Turn-state helpers, HTTP passthrough, WS forwarding/cache, and tests | 15 | +431 / -66 |
| 14: Email-scoped sessions | Derive Compact and Claude session identities from account email and workspace instead of local rows | Shared email helper, Compact probe, Claude rewrite/synthesis, and tests | 11 | +353 / -61 |
| 15: Heartbeat test timing | Use virtual time to exercise idle SSE comments without wall-clock scheduling assumptions | `service/gemini_sse_comment_compat_test.go` only | 1 | +17 / -12 |
| 16: Behavior-focused tests | Remove incidental request ordering, internal encoding and wording constraints while retaining routing, isolation and data-preservation checks | Eight audio, realtime and identity test files only | 8 | +67 / -42 |
| 17: Dedicated Codex API accounts | Forward native/public Responses and model catalogs without local protocol transforms; enforce dedicated groups and credential validity | New handler/service/repository helpers and tests, guarded account/group/transport/routes/billing changes, account UI | 55 | +2448 / -58 |
| 18: Codex API billing and entrypoints | Use the OAuth service-tier contract and select public/native Responses and model catalogs by request path, never client metadata | Service-tier billing and parity test, dedicated handler and handler/route tests | 5 | +86 / -15 |
| 19: Codex API error passthrough tests | Preserve plan/model/parameter errors, rate limits and SSE failures without local retries or cooldowns; allow subsequent requests | `server/routes/codex_api_gateway_test.go` only | 1 | +57 / -14 |
| 20: Codex API subscription endpoints | Align inference adapters and WebSocket relay with the gateway; record live SSE first-token and WS per-turn timing; skip account management and independent upstream credentials | Dedicated handler, shared endpoint policy, transport, inspection, resource cache, usage, WS relay timing and tests | 15 | +1434 / -90 |
| 21: Codex API Realtime inspection | Use the existing Realtime moderation protocol and session model for REST and WebSocket inspection | Dedicated WS handler, shared inspection and regression test | 3 | +30 / -6 |
| 22: Codex API handshake error bodies | Finish reading failed handshake bodies before the WebSocket library cancels its context | WebSocket transport and existing handshake test | 2 | +12 / -2 |
| 23: Codex API large-request bridge | Reuse HTTP bridging and complete connection-local replay, retain native continuation and bound Responses ingress/decompression | Dedicated HTTP/WS handlers, bridge, shared replay/relay/decoder helpers and tests | 13 | +1790 / -25 |
| 24: Codex API subscription quota | Query the configured gateway and show subscription windows through existing account usage loading; keep public inference routes unchanged | Account usage service, shared transport builder, provider wiring, account usage UI/types/batch eligibility and tests | 10 | +359 / -3 |
| 25: GPT-6.2 pricing regression | Verify Sol/Astra twelve-hour cache-write pricing with and without the pricing resolver; full model support is supplied by upstream | `service/openai_gpt62_downstream_test.go` | 1 | +31 / -0 |
| 26: Codex API manual reset | Query reset credits and redeem one after administrator confirmation using the account's configured gateway | Account usage and quota services, admin account cells and tests | 9 | +258 / -28 |
| 27: Inflight reservation error test | Assert that the reservation script propagates a Redis wrong-type error without relying on a released TCP port | Repository billing cache test | 1 | +4 / -2 |
| 28: Codex API request body errors | Answer exhausted body buffering with 503 and Retry-After and an oversized decoded body with 413; log one line per rejected body | Dedicated handler and its test | 2 | +109 / -3 |
| 29: Codex API allowance failover | Serve a request from the next usable account when one refuses it because no allowance is left; record the refusal for monitoring | Dedicated handler and its test | 2 | +482 / -24 |
| 30: Codex API session sharing | Divide Responses sessions among accounts tied for first place, by session id; move a Sign in with ChatGPT usage-limit refusal to the next account | Dedicated handler, group ordering and their tests | 4 | +106 / -10 |
| 31: Codex API WebSocket turn slots | Hold the user and account concurrency slots of a Responses WebSocket only while a turn is generating | Dedicated handlers, turn hooks in the shared WS relay, and tests | 7 | +652 / -15 |
| 32: Codex API failure attribution | Record upstream HTTP, handshake, stream and WebSocket turn failures in ops logs with the account, upstream status, error code and message; client bytes and billing are unchanged | Dedicated handlers, usage observer, HTTP bridge and tests | 7 | +510 / -60 |
| 33: Codex API request queue | Wait for a user slot and then for the first usable account with a free slot, with upstream's queue limits, instead of refusing at once; count buffered request bytes once | Dedicated handler, slot polling helper and tests | 6 | +408 / -69 |
| 34: Codex API backup accounts | Let OpenAI API key accounts join a Codex API group and serve through ordinary routing only when no Codex API account can: none usable, all refused (no allowance, login rejected), unreachable, or the request queue gave up | Group membership rule and ordering, dedicated handlers and tests | 10 | +373 / -50 |
| 35: Codex API quota estimate | When a gateway cannot read `wham/usage` (no Codex login), show the estimate an outside job stored in the account's `extra.codex_api_quota_estimate` | Account usage service and test | 2 | +42 / -1 |
| 36: Codex API refusal with a reset time | When every account refuses, relay the refusal that says when its allowance comes back, the earliest first, instead of the first one | Dedicated handler and test | 2 | +38 / -13 |
| 37: Codex API WebSocket turn billing | Bill every turn on a WebSocket under its own response id; under the connection's request id only the first turn was recorded | WebSocket handler and existing timing test | 2 | +5 / -0 |

## Behavior boundaries

- STT supports API-key and OAuth accounts. Its usage row has zero tokens and
  zero cost; it adds no audio pricing, balance/quota deductions, schema, or UI.
- Realtime standalone WebSocket sessions use API-key accounts. OAuth WebRTC
  calls use the Codex backend endpoint, then retain the selected account's
  bearer and account ID for the `call_id` sideband.
- Explicit `quicksilver=v1` calls use the Realtime REST handler. Default and
  `quicksilver=v2` calls retain upstream Live routing, attestation, call storage,
  and duration billing. The root `/realtime` route remains Grok-only.
- Astra behavior remains upstream-owned; these patches add no Astra override.
- Injected image, Spark, and todo guidance retains its text and feature gates,
  without product tags. Deduplication and Messages bridge detection use the
  guidance text. Python tool aliasing retains response restoration and
  collision checks; caller-authored text is not scrubbed.
- Patchset documentation stays on `patchset`. Release generation starts from
  upstream and applies the patches, without copying this page, `README.md`,
  or `RELEASE_POLICY.md` into `main`, `mirror/upstream-main`, or `patched`.
- Turn-state ownership preserves unknown client blobs and shared parent/shadow
  credentials. Provenance tracks the latest delivered state per session;
  native direct-WS fingerprint behavior is unchanged.
- Email-derived identities preserve mailbox local-part case and normalize only
  domain case and outer whitespace. Missing/invalid email stops Compact before
  forwarding; Claude keeps the caller's session ID and skips optional synthesis,
  while the device ID and account UUID are still the account's.
  Credit-redemption IDs and internal row-owned keys are unchanged.
- Codex API accounts use the OpenAI-only string type `codex-api` and dedicated
  groups. Configure the gateway deployment URL and gateway key, then bind the
  user's API key to that group. Native Responses and model requests use the
  native gateway endpoints; `/v1` requests use the gateway's compatible entrypoint.
  Sub2API selects endpoints by request path, not client headers or `client_version`.
  The gateway owns native/public interpretation within each endpoint.
  Direct HTTP and native WS forwarding preserve their request contracts. Compact
  uses its JSON facade. Model catalogs, request bodies and upstream errors are
  not locally mapped, repaired or synthesized; the one upstream error handled
  locally is the allowance refusal described below. Patch 20 also supports images,
  file upload, subscription transcription, search, memory trace summarization,
  Guardian inference, Responses/Guardian WebSocket, subscription call creation
  and Realtime/Live call sidebands. Direct Realtime sessions, modern Live
  sessions, Platform and account-management endpoints remain unsupported.
  Existing ordinary account paths remain unchanged.
  Files, previous responses and call sidebands retain their originating account
  through the existing cache, scoped to the caller's API key and group. A
  WebSocket keeps one account for its lifetime and rejects references owned by
  another account. Multipart wire bytes are preserved; inspection uses a copy.
- An HTTP request to a Codex API group moves to the next usable account, in
  priority order, when an account answers 429 with an error type or code of
  `usage_limit_reached`, `usage_not_included`, `insufficient_quota` or
  `credit_balance_exhausted`. Each account is tried at most once, with the same
  request body, and only the account that serves the request records usage; the
  recorded duration includes the refused attempts. If no further account can
  take the request, the client gets the first refusal unchanged; a different
  error from a later account is returned as is. Other 429s, other errors, 429
  bodies over 64 KiB, requests bound to one account and WebSocket connections
  use a single account. A WebSocket stays on one account because earlier turns
  and response references belong to it. Before each further attempt an ops error
  row is queued for the refused account, with status 200 and upstream status 429.
- A Codex API Responses WebSocket takes a user slot and an account slot for its
  handshake, returns them once it is open, and takes both again for each turn
  until the last active response has ended. Overlapping responses on one
  connection share the slots. A turn waits up to 60 seconds for each slot, the
  wait other WebSocket turns use for the user slot; without one the connection
  closes with 1013 before the turn reaches the gateway. The turn of a client
  that leaves during the wait is dropped. Guardian, Realtime and
  Live connections hold their slots until they close. The gateway's own
  concurrency limit still counts every open connection.
- Dedicated Responses WS requests at the shared bridge threshold, 15 MiB by
  default, can switch to HTTP. Complete matching history is retained only on
  that live connection and stream; missing history fails explicitly. After
  switching, the connection stays HTTP-only. Active native turns must finish
  before switching; HTTP warmups and incomplete item references are rejected.
  Responses HTTP/client WS bodies and replay payloads are bounded to 64 MiB;
  replay has at most 32 streams and 8 KiB correlation identifiers. Other
  dedicated endpoints retain 16 MiB. Codex API revision
  `92dd2b30d7534b6f44873c20c8d29b8e52a81589` defaults HTTP, decoded zstd and
  client WS limits to 64 MiB. Its `--max-request-bytes` flag or
  `CODEX_GATEWAY_MAX_REQUEST_BYTES` can override that limit; smaller gateway
  or proxy limits still apply. The 15 MiB bridge threshold remains local policy.
  No cross-connection history, persistence, or standalone public HTTP
  previous_response_id emulation is added. Canceled HTTP requests cannot report
  usage that the provider did not emit before cancellation.
- Dedicated forwarding retains local access, security, concurrency and billing
  controls. Codex API uses the same model/token/cache pricing and multipliers as
  normal OpenAI OAuth, including the service-tier response contract. No separate
  Codex API price configuration is required. Usage observation never changes
  forwarded bytes. Missing usage is not fabricated; unknown prices retain the
  same warning and zero-cost token-log behavior as other OpenAI accounts.

## Applying selected capabilities

Apply patches in numerical order. The complete series contains all 34 patches.
For separate capabilities:

- STT: 3, 4, 5, 6. Patch 3 supplies cached-token compatibility, not audio pricing.
- Realtime WebSocket: 7.
- Realtime transport without moderation: 4, 7, 8.
- Realtime moderation without REST: 7, 9.
- Integrated Realtime: 4, 7, 8, 9, 10.
- Docker publication, pnpm cache, cached-token parsing and caller-prompt
  preservation can be selected independently as patches 1, 2, 3 and 11.
- Patch 17 is authored after the full series and touches shared scheduler/routes
  context; apply it after patches 1-16. Its implementation is isolated from
  ordinary account request transformations.
- Patch 18 follows patch 17, aligns its billing contract with OAuth, and separates public and native paths.
- Patch 19 follows patch 18 and verifies the existing dedicated passthrough
  contract across public/native routes. It changes tests only; upstream errors
  remain visible to clients with their original status and body.
- Patch 20 follows patch 19 and expands subscription inference adapters. It
  shares one method/path allowlist across dispatch, transport and registration;
  no second permission system or independent upstream credentials are added.
  Live SSE timing reuses the configured OpenAI TTFT mode; WS timing reuses the
  relay's per-turn result, including deltas without response IDs in later turns.
  Compressed SSE timing stays unset because observation decodes it only after
  relay completion; nonstream responses do not synthesize a first-token time.
- Patch 21 follows patch 20 and selects the existing Realtime inspection
  contract for subscription calls and sidebands, without modifying wire bytes.
- Patch 22 follows patch 21 and retains complete HTTP error bodies when
  WebSocket dialing fails. It changes only transport body ownership and tests.
- Patch 23 follows patch 22 and reuses shared threshold, replay, SSE and relay
  mechanisms for dedicated Responses HTTP bridging. Native prepared frames use
  the native HTTP contract. Unprepared public frames use `/v1/responses`, but
  metadata-bearing frames become native-selected after the bridge adds
  `stream:true`; public model/tool/Lite adaptation is not supported for that
  shape. No selector header or metadata removal is added. Its
  bounded decompression rejects oversized output instead of returning a
  truncated inspection body. No account scheduling or billing schema changes.
- Patch 25 follows patch 24 and verifies GPT-6.2 Sol/Astra twelve-hour
  cache-write pricing with and without the pricing resolver. The complete
  model support is supplied by upstream, including identities, metadata,
  compatibility validation, frontend presets and request-time Ultrafast rates.
  Dedicated Codex API request and model-list passthrough remains unchanged.
- Patch 26 keeps reset-credit operations out of public inference routes. The
  gateway must permit the restricted usage, credit-list and consume endpoints.
  Refreshing the quota does not redeem a credit.
  All 34 patches are applied; no automatic duplicate skipping is enabled.
- Patch 28 follows patch 27 and changes only how the dedicated handler reports
  and logs request bodies it rejects.
- Patch 29 follows patch 28 and changes account selection in the same handler for
  allowance refusals. No schema, billing or account-order changes.
- Patch 31 follows patch 30 and uses the turn slot wait from upstream's WebSocket
  handler. The connection limit per API key and the idle timeout are unchanged.
- Patch 32 follows patch 31 and changes what the dedicated handlers write to ops
  error logs. Requests the gateway refuses itself are classified as before.
- Patch 33 follows patch 32. The wait uses `gateway.scheduling.fallback_wait_timeout`
  and `fallback_max_waiting`, sends no heartbeats, and ends in the same 503 as
  before. WebSocket handshakes do not wait.
- Patch 34 follows patch 33. It also moves a request past a Codex API account
  whose login is rejected or whose gateway cannot be connected to, with or
  without a backup. Requests bound to an account never reach a backup, and
  neither do endpoints ordinary routing does not serve.
- GPT-6 Sol/Luna and Claude Opus 5.5 support now comes from upstream; the early
  downstream import is no longer needed.

Runtime verification and replay against the automatically selected upstream
run in CI. Patch sizes and the manual review version are documentation only.

## Codex Realtime proxy configuration

Set these top-level keys in Codex `config.toml` when routing WebRTC through
this proxy. Use the proxy API base, without `/realtime/calls` or a call ID:

```toml
experimental_realtime_webrtc_call_base_url = "https://your-proxy.example/v1"
experimental_realtime_ws_base_url = "https://your-proxy.example/v1"
```

The HTTP override is `experimental_realtime_webrtc_call_base_url`; without it,
call creation uses the selected provider base. WebRTC sideband uses a separate
base that defaults to `https://api.openai.com/v1`, so setting only the provider
base does not route that connection through the proxy. Keep the existing Codex
authentication configured with the proxy key; these URL settings do not set it.

For V1, Codex appends `/realtime/calls` to the HTTP base and opens
`wss://your-proxy.example/v1/realtime?intent=quicksilver&call_id=...` for the
sideband. V3 uses `/v1/live` and `/v1/live/<call_id>` with these public API bases;
the proxy retains upstream Live handling for that protocol.

The [official configuration reference](https://developers.openai.com/codex/config-reference/)
documents the WebSocket override. The separate HTTP override and provider
fallback are in [Codex realtime setup](https://github.com/openai/codex/blob/main/codex-rs/core/src/realtime_conversation.rs),
with endpoint construction in [HTTP calls](https://github.com/openai/codex/blob/main/codex-rs/codex-api/src/endpoint/realtime_call.rs)
and [WebSocket methods](https://github.com/openai/codex/blob/main/codex-rs/codex-api/src/endpoint/realtime_websocket/methods.rs).
