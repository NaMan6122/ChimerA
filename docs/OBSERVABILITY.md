# Chimera Observability — Metrics, Health, Logs

## Endpoints

| Endpoint | Auth | Purpose |
|---|---|---|
| `GET /metrics` | none (like `/health`) | Prometheus exposition. In multi-tenant deploys, firewall it or scrape via the private network — it reveals per-provider request counts. |
| `GET /v1/health/providers` | Bearer / `x-api-key` | Parallel login probe per provider: `{object:"provider_health", data:[{provider, model, up, logged_in, last_success_unix, last_check_unix, last_error}], skipped?:[{provider, class, detail}]}` — `skipped` lists providers the pool dropped at startup (not served). Slow probes time out (15s budget); timed-out providers keep prior state with `last_error:"probe timeout"`. |

## Metrics

| Metric | Labels | Read it as |
|---|---|---|
| `chimera_chat_requests_total` | provider, model, code | request outcomes; burn-rate denominator |
| `chimera_response_duration_seconds` | provider, streaming | browser round-trip (buckets 1s–300s) |
| `chimera_provider_errors_total` | provider, reason (`lock_timeout`, or the canary class of a failed turn: `session_expired`, `protocol_drift`, `entitlement`, `waf_challenge`, `rate_limited`, `unreachable`) | why turns fail |
| `chimera_lock_wait_seconds` | provider | contention; grows before `provider_busy` 504s |
| `chimera_selector_fallback_total` | provider | **UI-change radar** — first-choice selector missed |
| `chimera_echo_retry_total` | provider | scrape-quality signal (response contained the prompt) |
| `chimera_http_requests_total` / `chimera_http_duration_seconds` | method, path, code | gateway-level traffic |
| `chimera_provider_up` | provider | 1 after a passing login probe, else 0 — **a login probe is not a turn**; see the canary below |
| `chimera_provider_last_success_timestamp` | provider | freshness of last good turn |

## Canary — does a real turn work right now?

Login probes lie by omission. On 2026-12-01, after two weeks unattended, only
1 of 7 browserless providers could answer a turn — yet grok, gemini and glm
had all passed their login probe (quota call, nonce scrape, token refresh),
deepseek's failed probe was waved through as "inconclusive", and
`chimera doctor` said OK. Only a real turn proves the chat path.
`chimera canary` sends one:

```bash
chimera canary                      # every provider with a session, one minimal turn each
chimera canary deepseek --json      # one provider, machine-readable
chimera canary --continuity         # + a second turn that must recall a codeword (upstream threading)
chimera canary --interval 15m       # loop; serve /metrics and /canary on 127.0.0.1:9469
```

It drives the transports in-process (same constructor + `Init` as the
`PROVIDER=all` pool), so no gateway has to be running. Each result is one of a
closed set of classes, shared with `chimera doctor --probe`, the gateway's
error `code` field and `chimera_provider_errors_total{reason}`:

| Class | Meaning | Next action |
|---|---|---|
| `ok` | a real answer came back | — |
| `session_expired` | credential rejected, or a guest/visitor credential | `chimera auth login <p>` |
| `protocol_drift` | session alive, request rejected/garbled (or `--continuity` recall failed) | upgrade, or capture with `<P>_DUMP` and report |
| `entitlement` | session alive, plan lacks the model/mode (grok "Model is not found") | pick an included model, or upgrade the plan |
| `waf_challenge` | anti-bot wall (captcha, Cloudflare, baxia, google.com/sorry) | `chimera auth verify <p>` |
| `rate_limited` | the account is throttled | wait |
| `unreachable` | DNS/TCP/TLS/timeout/5xx | check the network |
| `no_session` | no usable session file | `chimera auth login <p>` |

Exit status is 1 if any probed provider is not `ok` (with `all`, providers
that never had a session are listed but do not fail the run). Every probe is
a real chat turn on the account and lands in its history; `--interval` below
10s is refused. Transports that rotate refresh tokens (kimi, glm, qwen) write
the rotated token back to `auth_data/` — a gateway already running against the
same directory keeps the old one in memory, so prefer running the canary
where no gateway shares the sessions, or restart the gateway after — or
probe **through** the gateway:

```bash
chimera canary --gateway http://127.0.0.1:8000/v1 --continuity    # token: --token, CHIMERA_TOKEN, or API_TOKEN from .env
chimera canary --gateway https://chimera.example.ts.net/v1 --interval 15m
```

With `--gateway` the canary holds no session at all: each probe is a
non-streaming `POST /v1/chat/completions` (`model: chimera-<p>`, one
`X-Session-Id` per probe), so the gateway's own refresh-token rotation stays
authoritative and the canary is safe to schedule next to it — on the same
machine or from anywhere that can reach it (e.g. the CI relay of
docs/CI.md). The class is taken from the gateway's `error.code`; probes run
one at a time and the gateway's own `rate_limit_exceeded` 429 (its global
limiter, not the vendor) is retried. `all` means every `chimera-*` model in
`/v1/models` **plus** every provider in `/v1/health/providers` `skipped` —
a provider the gateway dropped at startup is reported as a failure with its
class (stage `init`, "gateway skipped it at startup") instead of silently
vanishing. A wrong token is `unreachable` with a token hint; a provider the
gateway neither serves nor skipped is `no_session`. Gateway mode also covers
DOM-only providers (claude), which in-process mode cannot drive.

With `--interval`, each round is published on the canary's own listener
(`--metrics-addr`, default `127.0.0.1:9469`; `/metrics` Prometheus, `/canary`
the last round as JSON):

| Metric | Labels | Read it as |
|---|---|---|
| `chimera_canary_status` | provider, class | 1 for the latest class, 0 for every other class (all written, so no `absent()`) |
| `chimera_canary_last_success_timestamp` | provider | last round classified `ok` |
| `chimera_canary_latency_seconds` | provider | wall time of the latest probe (init + turns) |
| `chimera_canary_runs_total` | provider, class | probes by outcome |

Alert sketch: `chimera_canary_status{class="ok"} == 0` for 2 rounds, or
`time() - chimera_canary_last_success_timestamp > 3600`.

## Logs

- `LOG_FORMAT=text` (default) keeps the historic `[name] LEVEL HH:MM:SS msg` layout.
- `LOG_FORMAT=json` emits one object per line (`ts, level, logger, msg, req_id?`) for Loki/ELK.
- Chat + streaming handlers tag lines with chi's request ID (`[req=…]` / `req_id`), so a slow turn in Grafana links to its exact log lines.

## Wiring Prometheus + Grafana + alerts

```bash
docker run -d -p 9090:9090 \
  -v $PWD/docker/prometheus.yml:/etc/prometheus/prometheus.yml \
  -v $PWD/docker/alerts.yml:/etc/prometheus/alerts.yml \
  prom/prometheus
# Grafana → import docker/grafana-dashboard.json
```

Alert rules (`docker/alerts.yml`): `ChimeraProviderDown` (login lost → re-login via VNC + `POST /v1/refresh`), `ChimeraSelectorFallbackSpike` (vendor UI change → inspect `selectors.go`), `ChimeraHighErrorRate`, `ChimeraSlowResponses`.

Multi-tenant: add one scrape target per tenant API port with a `tenant` label (see `docker/prometheus.yml`).

## SaaS mapping

- **Team dashboard**: Grafana panels above (rate, p50/p95, errors, fallback radar, up).
- **Solo/Team billing**: `chimera_chat_requests_total` is the usage counter Phase 2 metering builds on.
- **SLA proof**: `chimera_provider_up` + `last_success_unix` back the 99.5% target.
