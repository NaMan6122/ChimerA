# Changelog

All notable changes to Chimera are documented here. Format follows
[Keep a Changelog](https://keepachangelog.com/en/1.1.0/); versions link to
their GitHub releases. Cutting a release includes updating this file —
see [docs/DISTRIBUTION.md](docs/DISTRIBUTION.md).

## [Unreleased]

Every provider re-tested live after two weeks unattended (1 of 7 answered;
5 of 7 after this release), health checks that can no longer report a dead
session as OK, and new ways to use the stateful API from CI, shell pipes and
git hooks — plus upstream session forking.

### Added

- **`chimera canary [provider|all] [--json] [--continuity] [--interval dur]`**:
  one real minimal turn per provider with a session, driven in-process through
  the browserless transports (no gateway needed), classified into a closed
  vocabulary — `ok`, `session_expired`, `protocol_drift`, `entitlement`,
  `waf_challenge`, `rate_limited`, `unreachable`, `no_session` — with latency
  and a next action per failure. `--continuity` adds a second turn that must
  recall a codeword (proves upstream threading). Human table by default,
  `--json` for scripts, exit 1 if anything probed is not ok. `--interval`
  loops and serves `chimera_canary_status{provider,class}`,
  `chimera_canary_last_success_timestamp`, `chimera_canary_latency_seconds`
  and `chimera_canary_runs_total` on `--metrics-addr` (default
  `127.0.0.1:9469`). See docs/OBSERVABILITY.md.
- **`chimera canary --gateway <base-url> [--token t]`**: probe through a
  running gateway instead of in-process — no session is opened by the canary,
  so it no longer strands the gateway's rotated refresh tokens (kimi, glm,
  qwen) and can be scheduled beside it or from a remote machine. Covers
  DOM-only providers too. Classes come from the gateway's `error.code`;
  probes are sequential and the gateway's own limiter 429s are retried.
- **`GET /v1/health/providers` `skipped`**: providers the `PROVIDER=all` pool
  dropped at startup, with their canary class and detail. Previously they
  just vanished from `/v1/models`; `chimera canary --gateway all` now reports
  each as a failure.
- **`internal/canary.Classify`**: the shared error → class mapping, built from
  the real failure strings (DeepSeek `40003 INVALID_TOKEN`, Kimi refresh
  `HTTP 401`, GLM guest-session `429 status 10061`, grok `Model is not found`,
  qwen `RGV587_ERROR`, DeepSeek "Messages too frequent", gemini `[["e",4,…]]`).
- **`webapi.ErrNoSession`**: `LoadSession` wraps it for a present-but-unusable
  file (unparseable, empty token or cookie jar).
- **The relay pattern ([docs/CI.md](docs/CI.md))**: the gateway on your
  always-on machine holds the vendor sessions. CI reaches it over Tailscale,
  a Cloudflare Tunnel (with an Access service token) or any reverse proxy,
  and holds only a revocable per-repo `API_TOKENS` bearer token. Vendor
  cookies never go into CI. The doc covers token issue, overlap rotation and
  revocation, quotas, what a CI token can and cannot reach, and
  prompt-injection hygiene.
- **GitHub composite action** (`uses: NaMan6122/ChimerA@<ref>`, root
  `action.yml`). It sends one new message per step on
  `X-Session-Id: gha-<run_id>-<attempt>-<job>`, so every step of a job
  continues one upstream conversation and turn 2 never re-sends the diff.
  Inputs: `prompt`/`prompt-file`, `system` (sent on the first turn only),
  `files`/`context` with a `max-chars` cap, `output-file`, `headers`.
  Outputs: `response`, `response-file`, `session-id`, `turn`, `error`. The
  engine, `scripts/ci/chimera-ask.sh`, is bash + curl + jq only.
  - Always uses `stream:false`, so a provider failure cannot hide inside an
    HTTP 200 stream.
  - Retries only requests that never reached a vendor (connect failures,
    502/503, `rate_limit_exceeded`, `provider_busy`). A delivered turn is
    never sent twice.
  - The token stays in a 0600 header file, never on the command line, and is
    masked.
  - Refuses plain `http://` outside loopback or Tailscale.
  - Defangs workflow commands in server-supplied text.
  - Never logs model output.
- **Example workflows** in `examples/ci/`: two-turn PR review posted with
  `gh`, release-notes drafting from `git log`, and failing-test triage
  (advisory, `fail-on-error: false`).
- **`chimera ask` / `chimera-ask`**: a one-shot, pipe-friendly client.
  `git diff | chimera ask "review this"` attaches stdin as fenced context;
  `-s NAME` maps a name to a persisted session id so later runs continue the
  same upstream conversation (`--sessions` lists them, `--new` starts one over,
  `-c` follows up the last ask). `--stream` defaults on for a terminal,
  `--json` prints raw output, `--base-url`/`--token` or
  `CHIMERA_BASE_URL`/`CHIMERA_TOKEN`/`API_TOKEN`. Exit codes `0` ok, `1`
  provider error (including the HTTP-200 error delivered inside an SSE
  stream), `2` usage, `3` no gateway reachable. Ships both as a gateway
  subcommand and as a stdlib-only `chimera-ask` binary (~6 MB vs the
  gateway's ~22 MB) in every release archive, `./build.sh ask`, and the
  Homebrew formula.
- **`scripts/chimera.sh`**: the same core in one POSIX `sh` file needing only
  `curl` (`jq` optional, sed/awk fallback), for machines where nothing can be
  installed.
- **`examples/hooks/`**: `prepare-commit-msg` drafts a commit message from the
  staged diff, `pre-push` prints an advisory review per branch; both fail open
  with short timeouts and never block by default.
- **Upstream session forking (`POST /v1/sessions/fork`)**: branch a live
  `X-Session-Id` conversation into a new session that points at the SAME
  vendor conversation and parent message — full context, zero re-send cost;
  the source is untouched. `{"from","to"?,"model"}` → `{"session_id"}`; 404
  `session_not_found`, 409 `session_exists`, 501 `fork_unsupported`.
  Implemented through the optional `providers.Forker` interface on the
  chatgpt, deepseek, kimi, gemini and qwen browserless transports (GLM
  refuses: linear `conversation_id` only; Grok and DOM transports have no
  branch point). Fork is an atomic pointer copy (`webapi.ConvStore.Fork`);
  sibling turns stay serialized by the per-provider mutex, and a fork's
  first turn fails loudly instead of self-healing onto a fresh conversation
  that would drop the inherited context.
- **`chimera-spin -fork-from <session>`** starts a run as a branch of a live
  session (follows the source's compaction generation, inherits its ledger
  estimate, never calls `/v1/refresh`); **`/fork [id]`** in `chimera-chat`
  branches mid-conversation; MCP gains a **`fork`** tool.

### Changed

- **`chimera doctor` no longer says OK for a session it has not tested.**
  Offline, a parseable session file is `INFO — file present, liveness
  unverified` (a far-off JWT `exp` is not liveness: a kimi token "valid for 74
  days" was already refused). `doctor --probe` now sends the canary turn per
  session and reports its class (OK only for a real answer; FIX for
  session_expired / protocol_drift / entitlement / waf_challenge; WARN for
  rate_limited / unreachable), in addition to reading each gateway's
  `/v1/health/providers`.
- **Gateway provider errors are classified**: the OpenAI-style error gains
  `code` (the canary class) and the message ends with the next action
  (`re-export the session: chimera auth login deepseek`). HTTP status and
  `type: provider_error` are unchanged. The same applies to streaming error
  chunks and the MCP `chat` tool.
- **`chimera_provider_errors_total{reason}`**: failed turns are labelled with
  their class instead of the generic `send_error` (`lock_timeout` unchanged).
- The pool's startup line says what it proved: "login probe passed, turns
  unverified", and a skipped provider's warning names its class and fix.
- `chimera auth check` points at `chimera canary` for the live check.
- Gateway discovery moved from `cmd/chimera-chat` into a shared stdlib-only
  `internal/discover` package, so `chimera-chat` and `chimera ask` find
  gateways the same way. `chimera ask` identifies gateways through the
  unauthenticated, un-rate-limited `GET /` rather than `/v1/models`, so
  discovery does not spend the token bucket its own turn needs.

### Fixed

- **Kimi:** answers no longer leak `<REF>memory✦sandbox:///…</REF>` reference
  spans (emitted when account memory is on) — same class as ChatGPT's
  `<MemoryCite/>`. A literal `<REF>` without a URI is left alone.
- `.env.example` binds `API_HOST=127.0.0.1` (matching `chimera init`) instead of
  `0.0.0.0` next to the public sample token; Docker images are unaffected.
- `TestMonitorStartReadStop` waits 10 s (was 3 s) for the process to exit —
  it flaked under `-race` on a loaded CI runner.
- **Grok:** free accounts failed every turn with `403 Model is not found` —
  grok.com now gates the `auto`, `expert` and `heavy` modes behind SuperGrok
  tiers. The transport asks `/rest/modes` at startup and falls back to the
  account's server default (`fast` on free) when the configured
  `GROK_WEB_MODEL` is locked, logging the downgrade.
- **GLM:** guest (visitor) sessions are now rejected at login and startup with
  a clear message. chatglm.cn issues every visitor a refresh token before
  sign-in; an early harvest stored one, which refreshed fine but now fails
  every turn with `429 status 10061` since the site stopped serving guests.
- **Gemini:** an expired Google session was reported healthy — `/app`
  redirects a dead jar to the Google sign-in page, which carries its own
  `SNlM0e` nonce, so every turn then failed with an opaque
  `400 [["e",4,…]]`. The redirect now maps to `ErrSessionExpired` with the
  re-login command.
- **Gemini login:** `chimera auth login gemini` harvested the jar the moment
  `__Secure-1PSID` appeared — midway through Google's sign-in redirects,
  before `__Secure-1PSIDTS` / `SIDCC` are set — so a fresh login could store
  a jar Google already treats as signed out. Auth specs can now name
  companion cookies to wait for (bounded, 60 s).
- Startup hint for a missing session pointed at a removed spike script; it
  now says `chimera auth login <provider>`.
- **ChatGPT:** answers no longer leak `<MemoryCite />` tags (accounts with
  Memory on) or the private-use citation spans of web-search answers.
- **DeepSeek `40003 INVALID_TOKEN` is `ErrSessionExpired`** (also 40001/40002
  and `*_TOKEN` messages, at HTTP 200 or not, on every endpoint including the
  completion call). Previously Init waved it through as "probe inconclusive",
  the pool logged deepseek "ready", and every turn failed as a generic
  `provider_error`; now Init rejects the session and users get the re-export
  message.
- GLM: a body-level refresh rejection (HTTP 200, no token) wraps
  `ErrSessionExpired`. Qwen: a refused refresh (401/403) or a missing
  `refresh_token` cookie wraps `ErrSessionExpired`. Gemini: `/app` without an
  `SNlM0e` nonce wraps `ErrSessionExpired`.
- After a provider-wide `/v1/refresh`, a stateless client that re-sends its
  history now gets the full history upstream again. Before, it was still
  recognised as a continuation, and only the delta reached the fresh, empty
  conversation.

### Security

- **`X-Session-Id` is scoped to the authenticated tenant.** Previously the raw
  id was the provider's conversation key. On a gateway with several
  `API_TOKENS` tenants, a tenant that sent another tenant's session id
  continued that conversation and could read it back. This affected
  `/v1/chat/completions` (streaming and not) and `/v1/responses`, through
  the header or the `user` field. Keys are now derived from the tenant with a
  self-delimiting encoding, so no session string can forge another tenant's
  key. Gateway transcripts of non-operator tenants are stored as
  `<tenant>--<id>`.
- **`POST /v1/refresh` from an `API_TOKENS` tenant no longer wipes every
  tenant's conversations** on a multi-tenant browserless gateway. It starts a
  new conversation generation for that tenant on that provider only
  (`"scope":"tenant"`). The
  operator key, single-tenant gateways and DOM transports keep the
  provider-wide reset (`"scope":"provider"`).
- **Startup warning** when `API_HOST` is reachable beyond loopback and either
  no token is set or the docs' example token `chimera` is accepted.

### Deprecated

- `scripts/provider_assessment.py` covered 3 of 8 providers; it is now a thin
  wrapper that forwards to `chimera canary`.

## [v0.5.0](https://github.com/NaMan6122/ChimerA/releases/tag/v0.5.0) — 2026-11-14

One gateway, every subscription — browserless. `PROVIDER=all` now serves every
provider with an exported session in a single process with no Chromium, and
Docker gets a slim distroless image to match.

### Added — routing

- **Browserless multi-provider pool (`PROVIDER=all`)**: one gateway routes
  every `chimera-*` model that has a valid `auth_data/<provider>.json` session —
  no Chromium. `TRANSPORT=auto` prefers browserless and falls back to the DOM
  pool only when no browserless session initializes (or when
  `TRANSPORT_FALLBACK=dom` explicitly asks for a warm fallback). Per-provider
  mutexes serialize turns per account (the vendors' own single-stream design)
  while distinct providers run in parallel; one expired session takes down its
  provider, not the gateway. The same pool drives `chimera --mcp`. (spec 027)
- **`chimera auth login glm` and `chimera auth login kimi`**: GLM harvests the
  `chatglm_refresh_token` cookie (its raw value is the refresh credential);
  Kimi harvests the web-storage refresh token on `KIMI_WEB_URL` (`kimi.ai`,
  matching the JWT `aud`). `auth all` / `auth check` cover every browserless
  provider, and a test pins `authSpecs` to `webapi.Registered()` 1:1 so the
  login surface and the transport registry can never drift apart.

### Fixed — reliability

- **UTF-8-safe emulated streaming**: SSE chunks are cut on rune boundaries, so
  multi-byte characters (CJK, emoji, box-drawing) are never split into invalid
  sequences across chunk edges.
- **`GET /` reports the build version** (ldflags-stamped) instead of a
  hardcoded `0.1.0`.
- **`PROVIDER=glm` resolves its own URL** (was silently returning the ChatGPT
  URL).
- **Bounded conversation state**: browserless providers cap their
  thread→conversation maps (512, oldest-entry eviction), so ephemeral
  `X-Session-Id` values can no longer grow memory without bound.
- **GLM/Kimi `NewChat()` clears thread state**, so `POST /v1/refresh` recovers
  both the way it already recovers the other five.
- Telemetry labels gemini/grok/glm correctly instead of bucketing them under
  `model="unknown"`, and `chimera doctor` recognizes the v0.4 environment keys
  (`GLM_*`, `KIMI_WEB_*`, `SESSIONS_DIR`, `*_DUMP`) — `.env.example` is pinned
  by test so the doctor's key list and the real config cannot drift again.

### Added — distribution

- **`--target slim` Docker image**: distroless/static, non-root, ~33 MB,
  browserless `TRANSPORT=webapi`, `auth_data` + `logs` volumes, provider
  launcher symlinks, and a built-in `chimera -healthcheck` flag so the image
  gets a zero-shell `HEALTHCHECK`. The browser image drops `pip` for apt
  `python3-websockify`, and `docker-compose.yml` now mounts `./auth_data`, so
  exported sessions and rotated refresh tokens survive in containers.
- **`windows/arm64`** release zips alongside amd64.
- **Deterministic archives** (`GZIP=-n`, `zip -X`) and a Homebrew formula that
  no longer serves arm64 binaries to 32-bit ARM (`on_intel`/`on_arm` blocks).
- **`install.sh`** resolves the latest release via the `releases/latest` 302
  redirect — no more failing on GitHub's 60 req/hr unauthenticated API limit
  behind shared NATs and CI runners — executes only once fully downloaded
  (`main "$@"` guard against a truncated `curl | bash`), and gains `--quiet`.

### Hardened — release pipeline

- Tag releases are gated by a `verify` job (vet + `go test -race`).
- Pre-release tags (`v0.5.0-rc.1`) publish with `--prerelease` and skip the
  Homebrew tap: an RC can no longer hijack `releases/latest` or `brew upgrade`.
- Release artifacts are smoke-tested in CI before publish (formula syntax
  check, installer dry-run from `dist/`, version-stamp assertion).

### Docs

- README, ARCHITECTURE, PROVIDERS, API and CHAT-UI aligned with reality: eight
  consumer surfaces (seven browserless), per-vendor wire and continuity tables,
  all shipped endpoints (`/v1/refresh`, `/v1/usage`, `/metrics`), `call_<hex>`
  tool IDs, and the full error table.
- New **"Vendor UI / wire protocol drift"** issue template — structured failure
  modes, telemetry evidence (`chimera_transport_fallback_total`,
  `chimera_selector_fallback_total`, `chimera doctor --probe` output) and
  mandatory redaction checkboxes. `glm` added to the bug template, and a
  fresh-login hygiene checkbox rules out ordinary session expiry.

## [v0.4.0](https://github.com/NaMan6122/ChimerA/releases/tag/v0.4.0) — 2026-11-13

Two more browserless transports (GLM and Kimi) and a one-word way to start
them. Every provider except `claude` now runs without a browser.

### Added — providers

- **Zhipu GLM browserless transport** (`chimera-glm`):
  replays chatglm.cn's web API with refresh-token custody and one MD5
  header-signature (static public secret — no PoW, no VM). Live-verified at
  spike level before implementation; the parser is tested against the
  captured fixtures. Native server-side `conversation_id` continuity — the
  no-history invariant holds without transcript folding. `GLM_WEB_MODEL`
  selects the assistant (`auto`, `deepresearch`, or a raw 24-char
  assistant id); reasoning is parsed and counted, never persisted.
  A self-heal that abandons a conversation deletes the orphan server-side
  (off the response path, best-effort) so the account's history list stays
  clean; the delete's `status` envelope is honoured, since chatglm.cn
  reports a failed delete as HTTP 200.

- **Kimi browserless transport** (`chimera-kimi`):
  replays kimi.ai's Connect-protocol chat API with refresh-token custody —
  no signature, no proof-of-work, no JS challenge, only account
  rate-limiting. Events are `op`-driven (`set` replaces, `append` appends),
  the turn ends on `{"done":{}}`, and continuity is native
  (`chat_id` + `parent_id`), so the no-history invariant holds without
  transcript folding. `KIMI_WEB_MODEL` selects the model; the rotated
  refresh token is persisted on every refresh. The DOM `kimi/` transport
  stays as the fallback.

### Added — getting started

- **`chimera up`** starts every backend you have a session for, one gateway
  per provider on the first free port in 8000–8011, and supervises them
  (Ctrl-C stops all). `chimera up <provider>` starts just one, and the
  one-word forms `chimera-kimi`, `chimera-gpt`, `chimera-glm`, … are symlinks
  to the gateway that dispatch on `argv[0]`. This replaces the
  `TRANSPORT=webapi PROVIDER=… API_PORT=… chimera` incantation for the common
  case; the explicit form still works. `chimera-chat` discovers every backend
  automatically, so the TUI needs no configuration.

### Added — session tooling

- **Vault export**: `chimera sessions export --all -o <dir>` writes one
  runbook per session plus an `index.md` table (`--html` for HTML pages);
  idempotent on re-export.
- **`/sessions` picker (TUI)**: browse and view any preserved session from
  the chat UI, display only — the live conversation is untouched. Bare
  `/sessions` opens the picker; `/sessions <id>` restores directly.
- **Rehydrate — reuse without resumption**: `chimera-spin -from-session <id>`
  seeds a fresh upstream conversation with a budgeted digest of a preserved
  transcript (task, per-round digest, previous final answer);
  `chimera sessions rehydrate <id>` prints the same block standalone.
  Nothing is re-executed and the provider is never asked to remember.

## [v0.3.0](https://github.com/NaMan6122/ChimerA/releases/tag/v0.3.0) — 2026-11-13

### Added — agent hardening (SWE readiness)

- **`monitor` tool** (adapted from Anvaya-CLI spec-185): run a command in the
  background — `start` returns an id immediately, `read` polls the log tail +
  status, `stop` kills, `list` enumerates; ≤8 live monitors, 10s–1h timeout
  clamp, persistent until stopped or run end.
- **`git` tool**: read-only subcommands (status/diff/log/blame/…) with no
  shell in the path, so arguments can never execute as a second command.
- **Command budget**: `run_command`/`git` bounded by `-cmd-timeout`
  (default 5m, was a hard 60s); partial output still returns on timeout.
- **Context ledger**: the harness keeps a persisted working copy of the whole
  session (task, rounds, tool calls, results, replies) under
  `<sessions-dir>/ledgers/`, tagged by provider-side generation — visible
  context sizing without ever re-sending the copy. At `-compact-chars`
  (default 80k estimated chars) the loop **compacts**: fresh provider-side
  session (`<session>-cN`) seeded with a deterministic digest; harness-side
  session, transcript and ledger unchanged.
- **Resilience**: mid-run tool refusals get one re-asserting nudge instead of
  silently becoming the final answer; the client retries 429/5xx/connection
  errors (1s/3s backoff, ≤3 attempts) — permanent errors surface immediately.
- **Safety**: `-safe` advisory denylist for `run_command`/`monitor`; tool
  path confinement now resolves symlinks (spec-021 acceptance closed);
  `-max-rounds` default 8 → 16.
- Spec'd internally (022).

### Added — local history

- **Gateway session recording**: every provider turn through the
  OpenAI-compatible API (Open WebUI, Chatbox, curl, harnesses) is appended to
  a local transcript alongside spin and TUI history — one file per
  conversation, tagged `gateway` + provider, readable with the existing
  `chimera sessions list | show | export`.
- Stateless clients: a conversation's growing history lands in one transcript
  (stable digest of the opening); a client `X-Session-Id` names the file
  directly.
- `SESSIONS_DIR` env (default `~/.local/share/chimera/sessions`; empty
  disables). Failed turns are preserved as error notes; pre-flight rejections
  (too long, quota, rate limit) are not recorded.
- Multi-turn runbooks: later user messages now render inside the run; the
  first remains the Task.

### Fixed

- **DeepSeek empty replies**: DeepSeek's thinking stream now delivers the
  answer inside a `{"p":"response/fragments"}` patch with no `"o"` op (a full
  replacement snapshot, verified live 2026-11-13) instead of the old
  `"o":"APPEND"` increment. The parser dropped it, so thinking-mode turns
  populated reasoning but returned an empty message. The snapshot is now
  applied (fixture + regression test from the live capture), and a turn that
  is still empty after the fresh-chat retry fails with an error instead of a
  blank reply.

## [v0.2.0](https://github.com/NaMan6122/ChimerA/releases/tag/v0.2.0) — 2026-11-06

### Added — providers

- **Gemini browserless transport** — replays gemini.google.com's batchexecute
  API with cookie custody (`__Secure-1PSID` + rotating `1PSIDTS` + SAPISIDHASH),
  `SNlM0e`/`cfb2h` scraped from `/app`, and three-id continuation.
  Live-verified: a follow-up call recalls context that never crossed the wire.
- **Grok browserless transport** — replays grok.com's REST chat API with
  `sso` cookie custody and the accepted `x-statsig-id` fallback. Measured
  deviation, documented: Grok's model backend is stateless per turn, so the
  provider keeps the transcript and folds it (the no-history invariant does
  not hold on this path).
- `chimera-gemini` / `chimera-grok` model ids; `GEMINI_WEB_MODEL`,
  `GEMINI_WEB_THINKING`, `GROK_WEB_MODEL` selectors.

### Added — MCP stdio server

- `chimera --mcp`: Model Context Protocol over stdin/stdout — hand-rolled
  JSON-RPC 2.0, zero dependencies, protocol negotiation (2025-06-18).
- Tools: `chat{message, provider?, session_id?}`, `refresh{provider?}`,
  `providers`. Session continuity via the same manager as the HTTP API;
  metering keyed by the MCP client's name; provider errors are tool results
  (`isError`), not protocol errors; quota hints appended where the vendor
  exposes them.
- **stdout purity proven by test**: a chatty provider cannot corrupt the
  protocol stream.

### Added — harness (`chimera-spin`)

- **Task presets**: `-preset summarize|flashcards|eli12|cite-check|meeting-notes`
  — named prompt scaffolds with explicit output conventions; `-preset help`
  prints every scaffold.
- **`read_pdf` tool** — papers and slides via `pdftotext` (poppler), page-range
  slicing, workspace-confined, budgeted.
- **Compare mode**: `-models a,b,c` runs one task across providers and renders
  a side-by-side report with per-run stats and a qualitative agreement note.

### Added — sessions as readable runbooks

- `chimera sessions list | show | export` — the observe-only JSONL transcripts
  become indexed, human-readable Markdown runbooks (metadata, task, rounds
  with tool calls, final answer). Sessions are preservation, not resumption:
  the provider side expires; what you keep is the run.
- **Tags** (`chimera-spin -tag …`, `list --tag`), **full-text search**
  (`sessions search`), and **standalone HTML export**.

### Added — operability

- **`chimera doctor`**: sessions, provider session files, gateway ports,
  `pdftotext` availability, disk, `.env` sanity — OK/WARN/FIX with actionable
  hints; `--probe` reads live `/v1/health/providers`.
- **Provider quota surfaces**: where a vendor exposes quota (Grok),
  `/v1/health/providers` reports `remaining`/`total`.
- **Chat UI cookbook**: [`docs/CHAT-UI.md`](docs/CHAT-UI.md) — Open WebUI,
  LobeChat and Chatbox over the local gateway, with a validated compose file.

### Changed

- `internal/spin` declares **seven** tools (was six) and still imports nothing
  outside the standard library.

### Fixed

- `chimera sessions export <id> -o file` silently ignored `-o` (the flag
  package stops at the first positional) — flags now parse anywhere.
- Qwen's `auth status` no longer reports an expired token as healthy when the
  probe endpoint tolerates it (the `exp` claim is checked first).

## [v0.1.1](https://github.com/NaMan6122/ChimerA/releases/tag/v0.1.1) — 2026-11-05

### Fixed

- The generated Homebrew formula dropped its redundant explicit version
  stanza (`brew audit` flags it; the version scans from the release URL).

## [v0.1.0](https://github.com/NaMan6122/ChimerA/releases/tag/v0.1.0) — 2026-11-05

First tagged release.

### Added

- **Gateway** (`chimera`): OpenAI-compatible `/v1` (chat completions with
  emulated SSE and tool-call deltas, models, usage), token + multi-tenant
  auth, rate limiting, monthly quotas, SQLite metering, Prometheus metrics
  with a selector-fallback radar, health endpoints.
- **Providers**: ChatGPT, Claude, Qwen, DeepSeek, Kimi on two substrates —
  DOM (real Chromium, stealth + selector fallback) and browserless replay
  (ChatGPT Sentinel PoW, DeepSeek Keccak proof-of-work, Qwen request signing;
  Qwen completions captcha-blocked by vendor, documented).
- **`chimera-spin`**: the no-history harness — tool schemas declared on turn 1
  only, delta-only turns, observe-only JSONL transcripts.
- **`chimera-chat`**: TUI over the same loop (backend picker, scrollback,
  markdown, tool trace).
- **`chimera auth`**: login / status / check / import — one browser login per
  provider, sessions stored mode 0600.
- **Distribution**: curl installer with mandatory sha256 verification, tag-
  driven release pipeline (5 platform archives + checksums + Homebrew
  formula), Homebrew tap.
- Docker compose for the browser path (VNC login) and a tenant compose for
  managed deployments.
