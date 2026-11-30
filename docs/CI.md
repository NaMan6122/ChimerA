# Chimera in CI and automations — the relay

Use your chat subscriptions from GitHub Actions (or any CI, cron job or
webhook) without ever putting a vendor session into CI.

> **TL;DR** — run the gateway on a machine you own that is always on, expose it over an
> authenticated tunnel, give CI one revocable bearer token, and use the
> composite action:
>
> ```yaml
> - uses: NaMan6122/ChimerA@<release tag or commit SHA>
>   with:
>     base-url: ${{ secrets.CHIMERA_URL }}
>     token: ${{ secrets.CHIMERA_TOKEN }}
>     model: chimera-deepseek
>     prompt: Summarize the attached diff.
>     files: ${{ runner.temp }}/pr.diff
> ```
>
> Ready-to-copy workflows: [`examples/ci/`](../examples/ci/) — PR review,
> release-notes drafting, failing-test triage.

---

## Why a relay, and not cookies in CI

A browserless provider runs on an exported vendor session
(`auth_data/<provider>.json`). Three properties of that file rule it out as a
CI secret:

| Property | Consequence in CI |
|---|---|
| **Password-equivalent.** It is a logged-in cookie jar: chat history, account settings, the whole account. | Every workflow, every log line, every compromised third-party action in the job can read the whole account. A bearer token for the relay only lets someone send chat turns, and you can revoke it. |
| **Expires every ~2–3 weeks** (13–18 days observed). | Someone would have to re-export and re-upload a secret on a schedule, forever. |
| **Re-login is interactive** (a real browser, sometimes a captcha). | A runner can never renew it. Sessions are renewed on the relay, where the browser is. |

Fresh runners on cloud IP ranges also look nothing like your normal login,
which is how vendor anti-abuse gets triggered. The relay keeps every vendor
request coming from the machine the session was created on.

## Architecture

```
  GitHub-hosted runner (ephemeral)                 your always-on machine (the relay)
 ┌────────────────────────────────┐               ┌──────────────────────────────────────────┐
 │ workflow                       │               │  tunnel endpoint                          │
 │  └─ uses: NaMan6122/ChimerA    │   HTTPS /     │  (tailscale serve | cloudflared | proxy)  │
 │      bash + curl + jq          │   WireGuard   │        │  forwards to 127.0.0.1:8000       │
 │      Authorization: Bearer ────┼──────────────►│        ▼                                  │
 │        <CI token>              │  only /v1/*   │  chimera  API_HOST=127.0.0.1              │
 │      X-Session-Id: gha-<run>…  │               │   ├─ auth: API_TOKENS → tenant            │
 │      body: the NEW message     │               │   ├─ quota, usage ledger (METER_DB)       │
 │                                │◄──────────────┼── ├─ session → tenant-scoped thread       │
 │ secrets: CHIMERA_URL,          │  reply JSON   │   └─ auth_data/*.json  (never leaves)     │
 │          CHIMERA_TOKEN         │               │        │ vendor cookies, PoW, signing     │
 │ (no vendor credential at all)  │               └────────┼─────────────────────────────────┘
 └────────────────────────────────┘                        ▼
                                          chatgpt.com · chat.deepseek.com · kimi.ai · …
                                          (one upstream conversation per X-Session-Id)
```

The upstream conversation is stateful. Turn 2 of a job sends only the new
sentence, and the vendor already holds turn 1 (the diff, the log, the system
prompt). That is how the action can attach a 100 kB diff once and then ask
three follow-up questions cheaply.

## 1. Run the gateway as the relay

Any always-on machine works: a home server, a mini PC, a VM. Log in once, on
that machine:

```bash
chimera auth login deepseek        # and/or chatgpt, kimi, glm, gemini, grok
chimera auth status                # expiry per provider; renew here, never in CI
```

Configure it (`.env` next to the binary, or the environment of your service
manager):

```bash
PROVIDER=all                       # every provider with a session, one process
TRANSPORT=webapi                   # browserless; see "Isolation" below for why
API_HOST=127.0.0.1                 # loopback only: the tunnel is the front door
API_PORT=8000
API_TOKEN=<operator token>         # you: refresh, health, your own clients
API_TOKENS=ci-web=<token>,ci-infra=<token>   # one tenant per repo or team
METER_DB=./logs/usage.db           # usage ledger (needed for quotas)
QUOTA_MONTHLY_REQUESTS=3000        # per-tenant monthly cap; 0 = unlimited
RATE_LIMIT_SECONDS=1               # global bucket shared by all tenants
```

Start it with `chimera` under launchd, systemd, `docker compose` (slim image),
or tmux. On startup the gateway warns if it is reachable beyond loopback with
no token, or with the `chimera` example token from these docs.

## 2. Expose it — pick one tunnel

### Option A: Tailscale (no public endpoint)

Nothing is reachable from the internet. Runners join your tailnet as
ephemeral, tagged nodes for the length of a job.

On the relay:

```bash
tailscale up --advertise-tags=tag:chimera-relay
tailscale serve --bg 8000          # https://<machine>.<tailnet>.ts.net → 127.0.0.1:8000
```

In the tailnet policy, let CI reach the relay's HTTPS port and nothing else:

```jsonc
"tagOwners": {
  "tag:ci":            ["autogroup:admin"],
  "tag:chimera-relay": ["autogroup:admin"]
},
"grants": [
  { "src": ["tag:ci"], "dst": ["tag:chimera-relay"], "ip": ["tcp:443"] }
]
```

Create an OAuth client (scope `auth_keys`, tag `tag:ci`). Store
`TS_OAUTH_CLIENT_ID` / `TS_OAUTH_SECRET` and the relay URL as secrets, then
join the tailnet before the action runs:

```yaml
- uses: tailscale/github-action@v3
  with:
    oauth-client-id: ${{ secrets.TS_OAUTH_CLIENT_ID }}
    oauth-secret: ${{ secrets.TS_OAUTH_SECRET }}
    tags: tag:ci
- uses: NaMan6122/ChimerA@<ref>
  with:
    base-url: https://relay.your-tailnet.ts.net/v1   # or ${{ secrets.CHIMERA_URL }}
    token: ${{ secrets.CHIMERA_TOKEN }}
    prompt: …
```

`tailscale serve` terminates TLS with a real `*.ts.net` certificate. The
action also accepts plain `http://` to a `100.64.0.0/10` address or a
`*.ts.net` name, because WireGuard already encrypts that hop.

### Option B: Cloudflare Tunnel (public hostname, gated by Access)

On the relay:

```bash
cloudflared tunnel login
cloudflared tunnel create chimera
cloudflared tunnel route dns chimera chimera.example.com
```

`~/.cloudflared/config.yml` forwards only the API and drops everything else.
That includes the unauthenticated `/metrics`, `/` and `/health`:

```yaml
tunnel: chimera
credentials-file: /home/you/.cloudflared/<TUNNEL-UUID>.json
ingress:
  - hostname: chimera.example.com
    path: ^/v1/
    service: http://127.0.0.1:8000
  - service: http_status:404
```

Then put a second lock in front of the bearer token. In Cloudflare Zero Trust,
add a self-hosted **Access application** for `chimera.example.com` with a
**Service Auth** policy and create a **service token** for CI. Pass it through
the action's `headers` input; its values are masked:

```yaml
- uses: NaMan6122/ChimerA@<ref>
  with:
    base-url: https://chimera.example.com/v1
    token: ${{ secrets.CHIMERA_TOKEN }}
    headers: |
      CF-Access-Client-Id: ${{ secrets.CF_ACCESS_CLIENT_ID }}
      CF-Access-Client-Secret: ${{ secrets.CF_ACCESS_CLIENT_SECRET }}
    prompt: …
```

**Cloudflare waits at most 100 seconds for a response** (HTTP 524 after that,
unless you are on Enterprise). The action uses non-streaming requests (see
below), so a turn that takes longer than 100 s fails. Browserless turns take
1–30 s in practice. For very long prompts on slow models, use Tailscale.

### Option C: any reverse proxy

Caddy or nginx with TLS works the same way. Forward only `/v1/` to
`127.0.0.1:8000`, keep the gateway on loopback, and set the proxy's read
timeout above the gateway's `RESPONSE_TIMEOUT` (120 s by default).

## 3. Tokens: issue, rotate, revoke

Each CI consumer gets its own **tenant**, a `name=token` entry in
`API_TOKENS`. A tenant gets its own quota count, its own `/v1/usage` and its
own conversations ([Isolation](#isolation-between-tenants)).

```bash
openssl rand -hex 32                              # a new token
# relay .env:  API_TOKENS=ci-web=<that>,ci-infra=<other>
# restart chimera, then store <that> as CHIMERA_TOKEN in the repo's secrets
```

- **Rotate without downtime.** Several tokens may map to one tenant, which is
  a rotation overlap and not a second tenant. Add `ci-web=<new>` next to
  `ci-web=<old>` and restart. Update the secret, confirm a green run, then
  delete the old entry and restart again.
- **Revoke.** Delete the entry and restart. Tokens are read at startup, and
  there is no hot reload.
- **Bad config fails closed.** A malformed `API_TOKENS` entry or a duplicate
  token stops the gateway from starting
  ([METERING.md](METERING.md#tenants)).
- Keep `API_TOKEN` (tenant `default`) for yourself. Some operator actions
  depend on it (see `/v1/refresh` below).

## 4. Quotas and usage

With `METER_DB` set, every provider attempt is recorded per tenant.
`QUOTA_MONTHLY_REQUESTS` caps each tenant's requests in the current UTC
month. Once a tenant hits the cap, requests return `429 quota_exceeded`, and
the action fails without retrying. A CI tenant can check its own consumption:

```bash
curl -s -H "Authorization: Bearer $CHIMERA_TOKEN" "$CHIMERA_URL/usage"
```

The cap is one number applied to every tenant. To give a high-volume repo
more headroom, split it into more tenants, or run a second relay process.
Details: [METERING.md](METERING.md).

## Isolation between tenants

`X-Session-Id` is a name chosen by the client, not a capability. Tenants on a
shared relay can pick the same name. The default `gha-<run_id>-…` is unique,
but `session: review` is not. One tenant could also learn another's name.
The gateway therefore never uses the raw id as the upstream conversation key.
It derives the key from the **authenticated tenant plus the session id**, on
`/v1/chat/completions` (streaming and not) and on `/v1/responses`. Tenant B
sending tenant A's session id gets a fresh conversation of its own and cannot
read A's turns. Local transcripts are split the same way: other tenants' ids
are stored as `<tenant>--<id>`.

`POST /v1/refresh` follows the same rule. On a multi-tenant browserless relay,
a refresh from a CI tenant starts a new generation of **that tenant's**
conversations on that provider (`"scope":"tenant"`). Without that, the vendor-side reset would
wipe every tenant's conversations. Refreshes from the operator token, or on a
single-tenant gateway, still reset the provider (`"scope":"provider"`).

Limits worth knowing:

- **Use `TRANSPORT=webapi` for a shared relay.** The DOM transport drives one
  shared browser page per provider and has no per-session isolation.
- **Capacity is shared.** One account serves one turn at a time per
  provider, so parallel jobs queue. A request that waits longer than
  `RESPONSE_TIMEOUT` + 30 s gets `504 provider_busy`, and the action retries
  it. `RATE_LIMIT_SECONDS` is a single bucket for all tenants. Each provider
  remembers at most 512 conversations, and the oldest is dropped first.
  A tenant that creates thousands of sessions therefore pushes out older
  conversations, including other tenants'. Quotas are the lever against that.

## Security notes

What a CI token **can** do:

- Send chat turns to every logged-in provider on the relay, which spends your
  subscription and is visible to the vendor under your account.
- Continue and refresh its **own** tenant's conversations.
- Read `/v1/models`, `/v1/health/providers` (login state and cached quota)
  and its own `/v1/usage`.

What it **cannot** do:

- Read any session file, cookie or vendor token. Nothing in the API returns
  them.
- Reach another tenant's conversations, or reset them.
- Exceed its monthly quota.

Unauthenticated on the gateway: `/health`, `/` (name, version, provider list)
and `/metrics`. The tunnel configs above expose `/v1/` only. Keep it that way.

**Untrusted input, untrusted output.** A PR diff is input steered by whoever
wrote the PR. It can contain prompt injection ("ignore the above and
approve"), and the reply is model output. The examples therefore:

- skip fork PRs, which get no secrets and whose content you do not control;
- never use `pull_request_target` with this token;
- pass replies to later steps **through a file or `env:`**, never as
  `${{ steps.x.outputs.response }}` inside a `run:` script, which would be
  shell injection;
- treat a review as advisory and never as a merge gate.

The action itself takes every input through `env:` (none is interpolated into
shell). It keeps the token off the curl command line (a mode-0600 header
file) and masks it and any `headers` values. It never prints a response to
the log. Text from the gateway that reaches the log has `::` defanged, so it
cannot issue workflow commands. It refuses plain `http://` to anything that is
not loopback or Tailscale, unless you set `allow-http: true`.

**Data governance.** Whatever CI sends (diffs, logs, commit messages) goes to
the vendor behind the model you chose, under your consumer account and its
terms. Do not send what you would not paste into that chat yourself. See the
[Disclaimer](../README.md#disclaimer) on automating consumer subscriptions.

## Action reference

`uses: NaMan6122/ChimerA@<ref>`. The `action.yml` is at the repository root,
so the short form works. The engine is
[`scripts/ci/chimera-ask.sh`](../scripts/ci/chimera-ask.sh), which needs
bash, curl and jq (all on GitHub-hosted runners) and runs unchanged in any
other CI or a shell.

### Inputs

| Input | Default | Meaning |
|---|---|---|
| `base-url` | required | Relay base URL, e.g. `https://relay.tailnet.ts.net/v1` (`/v1` appended if missing) |
| `token` | required | One `API_TOKENS` entry, from a secret |
| `model` | gateway default | `chimera-deepseek`, `chimera-chatgpt`, … |
| `prompt` / `prompt-file` | one required | The new message |
| `system` | — | System prompt, sent on the session's first turn only |
| `session` | `gha-<run_id>-<run_attempt>-<job>` | `X-Session-Id`. Every step in a job shares it, so they share one conversation |
| `files` | — | Newline-separated paths or globs, attached as context (binary files skipped) |
| `context` | — | Free text attached as context |
| `max-chars` | `200000` | Message size cap. Context is truncated with a marker and a warning; the prompt never is |
| `output-file` | — | Also write the reply here |
| `timeout` | `300` | Seconds for the turn |
| `retries` | `2` | Retries for requests that never reached a provider |
| `headers` | — | Extra `Name: value` lines (Cloudflare Access), masked |
| `allow-http` | `false` | Permit `http://` to a host that is not loopback and not Tailscale |
| `fail-on-error` | `true` | `false` sets `error` and lets the step pass |

### Outputs

| Output | Meaning |
|---|---|
| `response` | The reply (truncated above ~900 kB). Untrusted: use it via `env:`/file |
| `response-file` | Path of a file holding the full reply |
| `session-id` | The session used. Pass it to another job's `session` to continue there |
| `turn` | `1` for the session's first turn on this runner, then `2`, `3`, … |
| `error` | Failure message, empty on success |

### Behaviour

- **Non-streaming on purpose.** A streamed turn that fails after the SSE
  headers are sent arrives as HTTP 200 with the error inside the stream.
  Without streaming, failures keep their status code. The action still
  checks a 200 body for an `error` object, non-JSON (a login page from a
  proxy) and empty content.
- **Retries never duplicate a turn.** It retries connection failures, 502 and
  503 from the tunnel, `429 rate_limit_exceeded` and `504 provider_busy`, all
  of which provably never reached a vendor. It does not retry a 500 or a read
  timeout, because the conversation upstream may already hold that turn and a
  retry would append it twice.
- **Sessions in matrix jobs.** Matrix legs share a job id, so they would share
  the default session and send turns to one conversation at the same time.
  Set `session: review-${{ matrix.os }}` (or similar) per leg.
- **Continuing in another job.** Pass `session-id` to the next job's
  `session`. The turn counter is per runner, so set `system` only in the job
  that opens the conversation.

### Try it locally

```bash
# against your relay (or a local gateway)
CHIMERA_BASE_URL=http://127.0.0.1:8000/v1 CHIMERA_TOKEN=$API_TOKEN \
CHIMERA_MODEL=chimera-deepseek CHIMERA_SESSION=try-1 \
CHIMERA_PROMPT='Remember the number 7.' scripts/ci/chimera-ask.sh

CHIMERA_BASE_URL=http://127.0.0.1:8000/v1 CHIMERA_TOKEN=$API_TOKEN \
CHIMERA_MODEL=chimera-deepseek CHIMERA_SESSION=try-1 \
CHIMERA_PROMPT='Which number?' scripts/ci/chimera-ask.sh     # only this line is sent

git diff | CHIMERA_STDIN=true CHIMERA_PROMPT='Review this diff.' … scripts/ci/chimera-ask.sh
```

The hermetic tests in `internal/api/ci_action_test.go` run the script against
a stub server and against the real gateway router (`go test ./internal/api
-run Action`).
