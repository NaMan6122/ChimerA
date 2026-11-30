# Chimera API — OpenAI-Compatible

Base URL: `http://localhost:8000`
Auth: `Authorization: Bearer <API_TOKEN>` (or `x-api-key` / `anthropic-api-key`). Set `API_TOKEN=""` to disable.

---

## Endpoints

### `GET /health`
Unauthenticated. Docker / K8s probe.

```json
{"status":"ok"}
```

### `GET /`
Gateway info.

```json
{"name":"Chimera Gateway","version":"0.4.0","status":"running","provider":"chatgpt"}
```

### `GET /v1/health/providers`
Per-provider login + quota snapshot for status pages and alerting. Requires auth like other `/v1/*`. Probes each provider's `IsLoggedIn` in parallel (15s budget; slow probes keep their previous state).

```json
{
  "object":"provider_health",
  "data":[
    {"provider":"grok","model":"chimera-grok","up":true,"logged_in":true,
     "last_success_unix":1770000000,"last_check_unix":1770000000,
     "quota":{"remaining":21}},
    {"provider":"qwen","model":"chimera-qwen","up":true,"logged_in":true}
  ]
}
```

- `quota` appears **only** for providers implementing the optional
  `providers.QuotaReporter` interface (currently grok, which caches its
  `/rest/rate-limits` reading at Init and after each turn — no background
  polling). Shape: `{remaining, total?, window?}`; `total`/`window` are
  omitted while unknown. A reporter with nothing cached emits no `quota`
  key at all.
- `last_error` is set when the last probe failed; `last_success_unix` /
  `last_check_unix` are unix seconds, omitted until the first event.
- `skipped` (present only when non-empty) lists providers the
  `PROVIDER=all` pool **dropped at startup** because their login probe
  failed: `[{"provider":"chatgpt","class":"session_expired","detail":"…"}]`.
  They are not served, so they are absent from `data` and `/v1/models`;
  `class` is a canary class (docs/OBSERVABILITY.md). Fix the session and
  restart the gateway to bring them back.

### `GET /v1/models`
Lists the active provider's model.

```bash
curl -H "Authorization: Bearer chimera" http://localhost:8000/v1/models
```
```json
{
  "object":"list",
  "data":[{"id":"chimera-chatgpt","object":"model","owned_by":"chatgpt"}]
}
```
Model IDs: `chimera-chatgpt`, `chimera-claude`, `chimera-qwen`, `chimera-deepseek`,
`chimera-kimi`, `chimera-gemini`, `chimera-grok`, `chimera-glm`. Unknown `model`
values are accepted and routed to the default provider (logged, never rejected).

### `POST /v1/chat/completions`
Core endpoint. Mirrors OpenAI Chat Completions. Browserless turns land in
~1–2 s (p50 measured on DeepSeek); DOM turns take 10–20 s. Streaming emits
OpenAI-format chunks with a `[DONE]` terminator.

#### Request

```json
{
  "model": "chimera-chatgpt",
  "messages": [
    {"role": "system", "content": "You are helpful."},
    {"role": "user", "content": "Hello!"}
  ],
  "stream": false,
  "tools": [
    {
      "type": "function",
      "function": {
        "name": "get_weather",
        "description": "Get weather for a city",
        "parameters": {"type":"object","properties":{"city":{"type":"string"}},"required":["city"]}
      }
    }
  ],
  "tool_choice": "auto"
}
```

- `messages[].content` may be string or array of `ContentPart` (`{type:"text", text:"…"}` plus future `{type:"image_url", image_url:{url:"…"}}`)
- `tool_choice`: `auto` (default), `required`, `none`, or `{"type":"function","function":{"name":"…"}}` — mapped to prompt phrasing.

#### Non-streaming response

```json
{
  "id":"chatcmpl-1714600000000",
  "object":"chat.completion",
  "created":1714600000,
  "model":"chimera-chatgpt",
  "choices":[{"index":0,"message":{"role":"assistant","content":"Hello! How can I …","tool_calls":null},"finish_reason":"stop"}],
  "usage":{"prompt_tokens":12,"completion_tokens":18,"total_tokens":30}
}
```
If tools requested and model emitted `{"tool_calls":[...]}`, they are parsed and returned in `message.tool_calls` with `finish_reason: "tool_calls"`; their JSON `arguments` are stringified per OpenAI spec.

#### Streaming response (`stream:true`)

`Content-Type: text/event-stream`

```
data: {"id":"…","object":"chat.completion.chunk","created":…,"model":"chimera-chatgpt","choices":[{"index":0,"delta":{"role":"assistant"}}]}

data: {"id":"…","object":"chat.completion.chunk","created":…,"model":"chimera-chatgpt","choices":[{"index":0,"delta":{"content":"Hello"}}]}

...

data: {"id":"…","object":"chat.completion.chunk","created":…,"model":"chimera-chatgpt","choices":[{"index":0,"finish_reason":"stop"}]}

data: [DONE]
```

Server buffers full browser response then emits 20-char chunks every 10ms. Compatible with `openai` SDK `stream=True`.

#### Tool calling (browser prompt engineering)

Since no native function-calling CDP, Chimera injects:

- For ChatGPT: `"You are in tool-calling mode. You have access to… output ONLY {\"tool_calls\":…}"`
- For Claude: `"You have access to external tools through a structured interface…"`
and parses the model's JSON output via `tools.ParseToolCalls`. Returned as standard OpenAI `tool_calls` with unique `call_<hex>` IDs; names are validated against the requested defs, so hallucinated calls are dropped (counted in `chimera_tool_name_reject_total`) instead of reaching your client. Next turn you send back `{"role":"tool","tool_call_id":"call_abc123","content":"Sunny, 25C"}` which is folded into `Tool result (call_abc123): Sunny, 25C` in the prompt.

#### cURL examples

```bash
# Simple chat
curl -X POST http://localhost:8000/v1/chat/completions \
  -H "Content-Type: application/json" -H "Authorization: Bearer chimera" \
  -d '{"model":"chimera-chatgpt","messages":[{"role":"user","content":"Explain quantum computing"}]}'

# Streaming
curl -N -X POST http://localhost:8000/v1/chat/completions \
  -H "Content-Type: application/json" -H "Authorization: Bearer chimera" \
  -d '{"model":"chimera-chatgpt","messages":[{"role":"user","content":"Write a story"}],"stream":true}'

# Claude provider (PROVIDER=claude)
curl -X POST http://localhost:8000/v1/chat/completions \
  -H "Authorization: Bearer chimera" \
  -d '{"model":"chimera-claude","messages":[{"role":"user","content":"Hello!"}]}'

# Qwen / DeepSeek via same endpoint (PROVIDER env selects backing browser)
```

#### Python OpenAI SDK

```python
from openai import OpenAI
client = OpenAI(base_url="http://localhost:8000/v1", api_key="chimera")
resp = client.chat.completions.create(model="chimera-chatgpt", messages=[{"role":"user","content":"Hello!"}])
print(resp.choices[0].message.content)

# Streaming
for chunk in client.chat.completions.create(model="chimera-chatgpt", messages=[{"role":"user","content":"Tell a joke"}], stream=True):
    if chunk.choices[0].delta.content:
        print(chunk.choices[0].delta.content, end="", flush=True)
```

---

### `POST /v1/responses`

Codex-style endpoint sharing the chat pipeline (provider routing, pre-flight guard,
quota, locks, telemetry, metering). Non-streaming only.

```bash
curl -X POST http://localhost:8000/v1/responses \
  -H "Content-Type: application/json" -H "Authorization: Bearer chimera" \
  -d '{"model":"chimera-chatgpt","instructions":"Be brief.","input":"Why is the sky blue?"}'
```

- `input`: string **or** item array (`message` with `input_text` blocks,
  `function_call_output` for tool follow-ups; unknown items ignored).
- `tools`: flat `{"type":"function","name","description","parameters"}` list.
- Output: `{id:"resp_…", object:"response", status:"completed",
  output:[{type:"message",…}|{type:"function_call",…}], usage:{input_tokens,…}}`.
- `stream:true` → 400 `streaming_unsupported`. Unknown `model` falls back to the
  default provider, like chat.

---

### `POST /v1/refresh`

Starts a fresh upstream conversation for a provider, discarding thread state.
Recover from stale conversations without a restart. Targets `?model=` / `?provider=`,
or a JSON body `{"model":"chimera-qwen"}`; defaults to the active provider.

```json
{"status":"ok","provider":"qwen","model":"chimera-qwen","scope":"provider","elapsed_ms":412}
```

`scope` says what was reset. `"provider"` means the provider's whole
conversation table, which is what happens for the operator key
(`API_TOKEN`), on single-tenant gateways and on DOM transports. On a
multi-tenant browserless gateway, a refresh from an `API_TOKENS` tenant
returns `"scope":"tenant"`. That caller's later turns on that provider,
including those with the same `X-Session-Id`, start fresh upstream
conversations, and other tenants' conversations are untouched.

> A `"scope":"provider"` refresh clears **every** thread of that provider,
> including sessions other clients are using and their forks; a
> `"scope":"tenant"` refresh moves that tenant to fresh conversations, which
> also detaches its forks. Do not call it around a fork.

### `POST /v1/sessions/fork`

Branches an existing `X-Session-Id` conversation **upstream**: the new session
points at the SAME vendor conversation and the SAME parent message as the
source, so its next turn continues from the full shared context without
re-sending any of it. The source session is untouched; the two diverge from
the fork point as sibling branches of the vendor's message tree (the shape the
vendor UI's own "edit message" produces). Use it to try two approaches from one
50k-token investigation, or to seed parallel sub-agents from one context.

```bash
curl -X POST http://localhost:8000/v1/sessions/fork \
  -H "Content-Type: application/json" -H "Authorization: Bearer chimera" \
  -d '{"from":"spin-1793","to":"spin-1793-b","model":"chimera-deepseek"}'
```
```json
{"object":"session.fork","session_id":"spin-1793-b","from":"spin-1793","provider":"deepseek","model":"chimera-deepseek"}
```

- `from` (required): a session that has completed at least one turn on this
  gateway process. `to` (optional): the branch's id; omitted → a minted
  `fork-<hex>`. `model`: which provider the session lives on (same routing as
  chat; defaults to the default provider).
- Continue the branch like any session: `X-Session-Id: <session_id>`. Its
  first turn should carry only the new message — the upstream conversation
  already holds the system prompt and tool schemas.
- Pure pointer copy: no vendor call, no provider lock. A fork taken while the
  source has a turn in flight branches from the source's last **completed**
  turn.
- Tenant-scoped: session ids are namespaced per API tenant, so a tenant can
  fork (or continue) only its own sessions; another tenant's id answers 404.
- A branch's **first** turn never self-heals onto a fresh conversation (that
  would silently drop the inherited context); it fails with `provider_error`
  instead, and the branch stays retryable. Later turns self-heal as usual.

| Status | `error.type` | When |
|---|---|---|
| 200 | — | branched |
| 400 | `invalid_request` | missing/invalid `from`, invalid `to`, `to` == `from` |
| 404 | `session_not_found` | `from` unknown to this tenant (never used, evicted, refreshed, gateway restarted) |
| 409 | `session_exists` | `to` already has an upstream conversation |
| 501 | `fork_unsupported` | the provider cannot branch (see below) |

| Provider (browserless) | Fork | Continuation it copies |
|---|---|---|
| chatgpt | ✅ | `conversation_id` + `parent_message_id` |
| deepseek | ✅ | chat session + `parent_message_id` |
| kimi | ✅ | `chat_id` + `parent_id` |
| gemini | ✅ | `(cid, rid, rcid)` triple — names the exact response candidate |
| qwen | ✅ | `chat_id` + `parent_id` (completions captcha-blocked upstream) |
| glm | 501 | `conversation_id` only — linear, nothing to branch at |
| grok | 501 | model side is stateless (client-side transcript folding) |
| DOM transports | 501 | the browser tab is the conversation |

**Concurrency.** Forks of one conversation share it upstream, so their turns
must never race for one parent (README known issue #1: DeepSeek `biz_code 26`).
They don't: every turn takes the per-provider mutex, so siblings are created
one after another.

### `GET /v1/usage`

Per-tenant usage over an inclusive window (`from`/`to` RFC3339; default: the
current UTC month). Requires metering (`METER_DB` set); `503 metering_disabled`
otherwise. Callers only ever see their own tenant.

```json
{"object":"usage","tenant":"acme","requests":42,"prompt_chars":9130,
 "completion_chars":180224,"errors":0,"by_provider":{"deepseek":30,"chatgpt":12},
 "quota_monthly":10000}
```

### `GET /metrics`

Prometheus exposition (unauthenticated like `/health`; front with a reverse
proxy in multi-tenant deploys). Covers request outcomes, response/lock-wait
histograms, transport fallbacks, PoW solve durations, and the
selector-fallback radar. Grafana dashboard and alert rules ship in `docker/`.

---

## Auth & Rate Limit

- All `/v1/*` require Bearer token if `API_TOKEN` set; `/health` and `/` are open.
- Token bucket: `RATE_LIMIT_SECONDS=2` → 1 request per 2s per gateway instance. 429 `{"error":"rate limit exceeded, try again later"}`.
- CORS: permissive (`allow_origins: *`) via chi middleware (same as Chimera's `CORSMiddleware`).

---

## Headers & Sessions

- `x-session-id` / `x-thread-id` (active): pins one upstream conversation.
  The id is scoped to the authenticated tenant, so two tenants using the same
  id get two separate conversations, and one tenant cannot continue another's
  ([CI.md](CI.md#isolation-between-tenants)). The OpenAI `user` field is
  accepted as a fallback carrier under the same rule.
  A stateless client that re-sends growing history is recognised by its
  conversation opening and only the new delta is sent upstream — turn 2 of a
  48k-char transcript carries ~400 chars, not the whole history.
  Session ids are scoped to the caller's tenant (`API_TOKENS`): two tenants
  sending the same id get two independent upstream conversations.
- `Content-Type: application/json` required.
- The lightweight clients — `chimera ask` / `chimera-ask`, the curl-only
  `scripts/chimera.sh`, and the git hooks in `examples/hooks/` — are built on
  exactly this: one user message per request plus a stable `X-Session-Id`.
  See [Lightweight clients](../README.md#lightweight-clients).

### Errors inside a stream

`stream:true` commits `200` and the SSE headers before the provider answers,
so a provider failure cannot change the status code. It arrives as one chunk
whose `delta.content` starts with `Error: ` **and** which carries
`finish_reason` in the same chunk (a real answer's finish chunk is empty), and
the stream closes **without** `data: [DONE]`. A client should treat either
signal as a failed turn; `chimera ask` exits `1` and never prints the chunk as
the answer.

---

## Errors

| Code | Body | When |
|------|------|------|
| 400 | `invalid_request` | bad JSON, missing user message, bad usage window |
| 400 | `message_too_long` | DOM pre-flight guard (`MAX_PROMPT_CHARS`; browserless exempt) |
| 400 | `streaming_unsupported` | `stream:true` on `/v1/responses` |
| 401 | `unauthorized` | bad/missing Bearer |
| 404 | `session_not_found` | `/v1/sessions/fork` source unknown to this tenant |
| 409 | `session_exists` | `/v1/sessions/fork` destination already in use |
| 429 | `rate_limit_exceeded` | global token bucket empty |
| 429 | `quota_exceeded` | tenant's monthly `QUOTA_MONTHLY_REQUESTS` exhausted |
| 500 | `provider_error` | provider failure mid-turn; `error.code` carries the class (see below) |
| 501 | `fork_unsupported` | provider cannot branch a session |
| 504 | `provider_busy` | provider lock held past the timeout budget |

A `provider_error` also carries `error.code` — the same closed vocabulary
`chimera canary` reports: `session_expired`, `protocol_drift`, `entitlement`,
`waf_challenge`, `rate_limited`, `unreachable` — and the message ends with the
next action, e.g.
`{"error":{"type":"provider_error","code":"session_expired","message":"provider error (session_expired): session expired: deepseek error 40003: INVALID_TOKEN … — re-export the session: chimera auth login deepseek"}}`.
The HTTP status stays 500 for compatibility.

---

## Provider Model Matrix

| Env PROVIDER | Model ID | Transport | Vision | Files | Image gen |
|--------------|----------|-----------|--------|-------|-----------|
| chatgpt | chimera-chatgpt | webapi + dom | TODO | TODO | via DOM scrape (planned) |
| claude | chimera-claude | dom | TODO | TODO | 501 for now |
| qwen | chimera-qwen | webapi ⚠️ + dom | TODO | TODO | — |
| deepseek | chimera-deepseek | webapi + dom | TODO | TODO | — |
| kimi | chimera-kimi | webapi + dom | TODO | TODO | — |
| gemini | chimera-gemini | webapi | TODO | TODO | — |
| grok | chimera-grok | webapi | TODO | TODO | — |
| glm | chimera-glm | webapi | TODO | TODO | — |
