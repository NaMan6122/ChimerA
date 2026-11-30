#!/usr/bin/env bash
# chimera-ask.sh — send ONE new message to a Chimera gateway and continue an
# upstream conversation pinned by X-Session-Id.
#
# This is the engine of the repository's GitHub composite action (action.yml)
# and works unchanged in any CI or shell: it needs bash, curl and jq only.
# The gateway keeps the conversation upstream, so every call sends just the
# new prompt (plus any context you attach) — never the history.
#
# Configuration is environment-only (the action maps its inputs onto these):
#
#   CHIMERA_BASE_URL      required  gateway base, e.g. https://relay.example.ts.net/v1
#                                   (/v1 is appended when missing)
#   CHIMERA_TOKEN         required  bearer token (one API_TOKENS entry on the relay)
#   CHIMERA_MODEL                   chimera-* model id ("" = gateway default)
#   CHIMERA_PROMPT                  the message text, or
#   CHIMERA_PROMPT_FILE             a file holding it ("-" = stdin)
#   CHIMERA_SYSTEM                  system prompt, sent on the session's first turn only
#   CHIMERA_SESSION                 X-Session-Id (default: gha-<run_id>-<attempt>-<job>)
#   CHIMERA_FILES                   newline-separated paths/globs attached as context
#   CHIMERA_CONTEXT                 free text attached as context
#   CHIMERA_STDIN=true              attach stdin as context
#   CHIMERA_MAX_CHARS               cap on the message size in bytes (default 200000)
#   CHIMERA_OUTPUT_FILE             also write the response here
#   CHIMERA_TIMEOUT                 seconds for the whole turn (default 300)
#   CHIMERA_RETRIES                 retries for requests that never reached a provider (default 2)
#   CHIMERA_RETRY_DELAY             seconds between retries (default 5)
#   CHIMERA_HEADERS                 extra "Name: value" lines (e.g. Cloudflare Access service token)
#   CHIMERA_ALLOW_HTTP=true         permit plain http:// to a non-loopback, non-tailnet host
#   CHIMERA_FAIL_ON_ERROR=false     report failures via the `error` output and exit 0
#
# Outputs (to $GITHUB_OUTPUT when set, else the response goes to stdout):
#   response, response-file, session-id, turn, error
#
# Secrets: the token and extra header values are masked in Actions logs, kept
# off the curl command line (a 0600 header file), and never printed. Response
# text is never echoed to the log either: it is model output steered by
# whatever was in the prompt, so it is treated as untrusted data.

set -euo pipefail
umask 077

state_root="${RUNNER_TEMP:-${TMPDIR:-/tmp}}"
work="$(mktemp -d "${state_root%/}/chimera-ask.XXXXXX")"
trap 'rm -rf "$work"' EXIT

in_actions() { [ "${GITHUB_ACTIONS:-}" = "true" ]; }

# Server- and model-supplied text must not be able to issue workflow commands
# (lines starting with "::") when it reaches the log.
defang() { sed -e 's/::/: :/g' | tr -d '\r'; }

log() { printf 'chimera: %s\n' "$*" >&2; }

warn() {
	if in_actions; then
		printf '::warning title=chimera::%s\n' "$(printf '%s' "$*" | defang | tr '\n' ' ')"
	else
		log "warning: $*"
	fi
}

set_output() { # name value
	[ -n "${GITHUB_OUTPUT:-}" ] || return 0
	local delim
	delim="CHIMERA_EOF_$(od -An -N16 -tx1 /dev/urandom | tr -d ' \n')"
	{
		printf '%s<<%s\n' "$1" "$delim"
		printf '%s\n' "$2"
		printf '%s\n' "$delim"
	} >>"$GITHUB_OUTPUT"
}

fail() {
	local msg
	msg="$(printf '%s' "$*" | defang | tr '\n' ' ')"
	set_output error "$msg"
	if in_actions; then
		printf '::error title=chimera::%s\n' "$msg"
	else
		log "error: $msg"
	fi
	if [ "${CHIMERA_FAIL_ON_ERROR:-true}" = "false" ]; then
		exit 0
	fi
	exit 1
}

for bin in curl jq; do
	command -v "$bin" >/dev/null 2>&1 || fail "$bin is required on PATH"
done

# ── Secrets first: mask before anything else can print ─────────────────────

token="${CHIMERA_TOKEN:-}"
[ -n "$token" ] || fail "token is empty — store one API_TOKENS entry from the relay as a secret"
case "$token" in
*[[:space:]]* | *[[:cntrl:]]*) fail "token contains whitespace or control characters" ;;
esac
if in_actions; then printf '::add-mask::%s\n' "$token"; fi

hdr="$work/headers"
: >"$hdr"
chmod 600 "$hdr"
printf 'Authorization: Bearer %s\n' "$token" >>"$hdr"
if [ -n "${CHIMERA_HEADERS:-}" ]; then
	while IFS= read -r line || [ -n "$line" ]; do
		line="${line%$'\r'}"
		[ -n "${line//[[:space:]]/}" ] || continue
		name="${line%%:*}"
		value="${line#*:}"
		value="${value#"${value%%[![:space:]]*}"}"
		if [ "$name" = "$line" ] || ! [[ "$name" =~ ^[A-Za-z0-9-]+$ ]] || [ -z "$value" ]; then
			fail "headers: each line must be 'Name: value' (got a malformed line)"
		fi
		case "$(printf '%s' "$name" | tr '[:upper:]' '[:lower:]')" in
		authorization | x-session-id | content-type | host | content-length)
			fail "headers: $name is managed by the action" ;;
		esac
		if in_actions; then printf '::add-mask::%s\n' "$value"; fi
		printf '%s: %s\n' "$name" "$value" >>"$hdr"
	done <<<"$CHIMERA_HEADERS"
fi

# ── Endpoint ───────────────────────────────────────────────────────────────

base="${CHIMERA_BASE_URL:-}"
base="${base%"${base##*[![:space:]]}"}"
base="${base#"${base%%[![:space:]]*}"}"
[ -n "$base" ] || fail "base-url is empty"
base="${base%/}"
case "$base" in
*/v1) ;;
*) base="$base/v1" ;;
esac

hostport="${base#*://}"
hostport="${hostport%%/*}"
hostport="${hostport##*@}"
if [[ "$hostport" == \[* ]]; then
	host="${hostport%%]*}]"
else
	host="${hostport%%:*}"
fi
host="$(printf '%s' "$host" | tr '[:upper:]' '[:lower:]')"

# Plain http is only acceptable where the network itself is the encryption:
# loopback, or a Tailscale address (WireGuard end to end).
plain_http_ok() {
	case "$host" in
	localhost | 127.* | "[::1]" | *.ts.net) return 0 ;;
	esac
	if [[ "$host" =~ ^100\.([0-9]+)\.[0-9]+\.[0-9]+$ ]]; then
		local o="${BASH_REMATCH[1]}"
		[ "$o" -ge 64 ] && [ "$o" -le 127 ] && return 0
	fi
	return 1
}

case "$base" in
https://*) ;;
http://*)
	if ! plain_http_ok && [ "${CHIMERA_ALLOW_HTTP:-false}" != "true" ]; then
		fail "refusing to send the token over plain http to $host — use https (Cloudflare Tunnel, tailscale serve) or set allow-http: true"
	fi
	;;
*) fail "base-url must start with https:// or http://" ;;
esac

# ── Session ────────────────────────────────────────────────────────────────

session="${CHIMERA_SESSION:-}"
if [ -z "$session" ]; then
	if [ -n "${GITHUB_RUN_ID:-}" ]; then
		job="$(printf '%s' "${GITHUB_JOB:-job}" | tr -c 'A-Za-z0-9._-' '_')"
		session="gha-${GITHUB_RUN_ID}-${GITHUB_RUN_ATTEMPT:-1}-${job}"
	else
		session="local-$(date +%s)-$$"
		log "session: $session (set CHIMERA_SESSION to continue it)"
	fi
fi
if ! [[ "$session" =~ ^[A-Za-z0-9._:-]{1,200}$ ]]; then
	fail "session must be 1-200 characters of [A-Za-z0-9._:-]"
fi
printf 'X-Session-Id: %s\nContent-Type: application/json\n' "$session" >>"$hdr"

model="${CHIMERA_MODEL:-}"

# Per-runner turn counter, so a system prompt is sent once per conversation
# and callers can tell turn 1 from a continuation.
state_dir="${state_root%/}/chimera-action"
mkdir -p "$state_dir"
state_key="$(printf '%s__%s' "$session" "${model:-default}" | tr -c 'A-Za-z0-9._-' '_')"
turn_file="$state_dir/$state_key.turns"
prev_turns=0
if [ -f "$turn_file" ]; then
	prev_turns="$(tr -dc '0-9' <"$turn_file")"
	prev_turns="${prev_turns:-0}"
fi
turn=$((prev_turns + 1))

# ── Message ────────────────────────────────────────────────────────────────

prompt_file="$work/prompt"
if [ -n "${CHIMERA_PROMPT:-}" ] && [ -n "${CHIMERA_PROMPT_FILE:-}" ]; then
	fail "set prompt or prompt-file, not both"
elif [ -n "${CHIMERA_PROMPT:-}" ]; then
	printf '%s' "$CHIMERA_PROMPT" >"$prompt_file"
elif [ "${CHIMERA_PROMPT_FILE:-}" = "-" ]; then
	cat >"$prompt_file"
elif [ -n "${CHIMERA_PROMPT_FILE:-}" ]; then
	[ -f "$CHIMERA_PROMPT_FILE" ] || fail "prompt-file not found: $CHIMERA_PROMPT_FILE"
	cat "$CHIMERA_PROMPT_FILE" >"$prompt_file"
else
	fail "one of prompt or prompt-file is required"
fi
[ -s "$prompt_file" ] || fail "prompt is empty"

ctx="$work/context"
: >"$ctx"

attach_file() { # path
	local f="$1" n
	[ -e "$f" ] || fail "files: not found: $f"
	[ -f "$f" ] || fail "files: not a regular file: $f"
	n="$(wc -c <"$f" | tr -d ' ')"
	if [ "$n" -gt 0 ] && ! LC_ALL=C grep -Iq . "$f"; then
		warn "files: skipping binary file $f"
		return 0
	fi
	{
		printf '\n===== FILE: %s (%s bytes) =====\n' "$f" "$n"
		cat "$f"
		printf '\n===== END FILE: %s =====\n' "$f"
	} >>"$ctx"
}

if [ -n "${CHIMERA_FILES:-}" ]; then
	while IFS= read -r pat || [ -n "$pat" ]; do
		pat="${pat%$'\r'}"
		pat="${pat#"${pat%%[![:space:]]*}"}"
		pat="${pat%"${pat##*[![:space:]]}"}"
		[ -n "$pat" ] || continue
		case "$pat" in
		*[\*\?\[]*)
			matched=0
			while IFS= read -r f; do
				[ -n "$f" ] || continue
				matched=1
				attach_file "$f"
			done < <(compgen -G "$pat" || true)
			[ "$matched" = 1 ] || fail "files: no match for $pat"
			;;
		*) attach_file "$pat" ;;
		esac
	done <<<"$CHIMERA_FILES"
fi

if [ -n "${CHIMERA_CONTEXT:-}" ]; then
	{
		printf '\n===== CONTEXT =====\n'
		printf '%s' "$CHIMERA_CONTEXT"
		printf '\n===== END CONTEXT =====\n'
	} >>"$ctx"
fi

if [ "${CHIMERA_STDIN:-false}" = "true" ]; then
	[ "${CHIMERA_PROMPT_FILE:-}" != "-" ] || fail "stdin is already the prompt (prompt-file: -)"
	{
		printf '\n===== STDIN =====\n'
		cat
		printf '\n===== END STDIN =====\n'
	} >>"$ctx"
fi

max_chars="${CHIMERA_MAX_CHARS:-200000}"
[[ "$max_chars" =~ ^[0-9]+$ ]] || fail "max-chars must be a number"
prompt_bytes="$(wc -c <"$prompt_file" | tr -d ' ')"
ctx_bytes="$(wc -c <"$ctx" | tr -d ' ')"
[ "$prompt_bytes" -le "$max_chars" ] || fail "prompt alone is $prompt_bytes bytes, over max-chars=$max_chars"
budget=$((max_chars - prompt_bytes))
if [ "$ctx_bytes" -gt "$budget" ]; then
	head -c "$budget" "$ctx" >"$ctx.cut"
	printf '\n\n[... context truncated by the chimera action: %s of %s bytes dropped ...]\n' \
		"$((ctx_bytes - budget))" "$ctx_bytes" >>"$ctx.cut"
	mv "$ctx.cut" "$ctx"
	warn "context truncated to fit max-chars=$max_chars (dropped $((ctx_bytes - budget)) of $ctx_bytes bytes)"
fi

msg="$work/message"
cat "$prompt_file" >"$msg"
if [ -s "$ctx" ]; then
	printf '\n' >>"$msg"
	cat "$ctx" >>"$msg"
fi

system="${CHIMERA_SYSTEM:-}"
if [ -n "$system" ] && [ "$prev_turns" -gt 0 ]; then
	log "session $session already holds the system prompt (turn $turn); not re-sending it"
	system=""
fi

body="$work/body.json"
# stream:false on purpose: a streamed turn that fails after the SSE headers
# are committed arrives as HTTP 200 with the error inside the stream.
jq -n --rawfile msg "$msg" --arg model "$model" --arg system "$system" '{
	model: $model,
	stream: false,
	messages: ((if $system != "" then [{role: "system", content: $system}] else [] end)
		+ [{role: "user", content: $msg}])
}' >"$body"

# ── Request ────────────────────────────────────────────────────────────────

timeout="${CHIMERA_TIMEOUT:-300}"
retries="${CHIMERA_RETRIES:-2}"
delay="${CHIMERA_RETRY_DELAY:-5}"
for v in "$timeout" "$retries" "$delay"; do
	[[ "$v" =~ ^[0-9]+$ ]] || fail "timeout, retries and retry-delay must be whole numbers"
done

resp="$work/response.json"
url="$base/chat/completions"
attempt=0
log "turn $turn of session $session -> ${model:-<default model>} ($(wc -c <"$msg" | tr -d ' ') bytes)"

while :; do
	attempt=$((attempt + 1))
	: >"$resp"
	set +e
	http="$(curl -sS --connect-timeout 20 --max-time "$timeout" \
		-H @"$hdr" --data-binary @"$body" \
		-o "$resp" -w '%{http_code}' "$url" 2>"$work/curl.err")"
	rc=$?
	set -e

	# Retry only what provably never reached a provider. A POST that may have
	# been delivered is never repeated: the conversation is stateful upstream,
	# and a duplicate would append the same turn twice.
	retry=""
	if [ "$rc" -eq 6 ] || [ "$rc" -eq 7 ]; then
		retry="cannot connect ($(defang <"$work/curl.err" | head -c 200))"
	elif [ "$rc" -eq 0 ]; then
		etype="$(jq -r '.error.type? // empty' "$resp" 2>/dev/null || true)"
		case "$http" in
		429) [ "$etype" = "rate_limit_exceeded" ] && retry="gateway rate limit" ;;
		502 | 503) retry="HTTP $http from the relay path" ;;
		504) [ "$etype" = "provider_busy" ] && retry="provider busy" ;;
		esac
	fi
	if [ -n "$retry" ] && [ "$attempt" -le "$retries" ]; then
		warn "attempt $attempt: $retry; retrying in ${delay}s"
		sleep "$delay"
		continue
	fi
	break
done

if [ "$rc" -ne 0 ]; then
	case "$rc" in
	28) fail "timed out after ${timeout}s — the turn may still complete upstream; raise timeout or check the relay" ;;
	*) fail "request failed (curl exit $rc): $(defang <"$work/curl.err" | head -c 300)" ;;
	esac
fi

if [ "$http" != "200" ]; then
	detail="$(jq -r '.error | if type == "object" then "\(.type // "error"): \(.message // "")" elif type == "string" then . else empty end' "$resp" 2>/dev/null || true)"
	[ -n "$detail" ] || detail="$(head -c 300 "$resp" | tr '\n' ' ' | defang)"
	case "$http" in
	401) fail "HTTP 401 from the gateway: the token is not in the relay's API_TOKEN/API_TOKENS" ;;
	429) fail "HTTP 429: $detail" ;;
	524) fail "HTTP 524: Cloudflare gave up waiting for the relay (100 s origin limit) — shorten the turn or use Tailscale" ;;
	*) fail "HTTP $http: $detail" ;;
	esac
fi

jq -e 'type == "object"' "$resp" >/dev/null 2>&1 ||
	fail "HTTP 200 but the body is not JSON (a proxy or login page in front of the relay?): $(head -c 200 "$resp" | tr '\n' ' ' | defang)"
if jq -e 'has("error") and .error != null' "$resp" >/dev/null; then
	fail "HTTP 200 with an error body: $(jq -r '.error.message? // .error' "$resp" | head -c 300)"
fi
jq -e '.choices[0].message.content | type == "string" and length > 0' "$resp" >/dev/null 2>&1 ||
	fail "HTTP 200 but no assistant content in the response"

# ── Outputs ────────────────────────────────────────────────────────────────

out_file="${CHIMERA_OUTPUT_FILE:-}"
if [ -z "$out_file" ]; then
	out_file="$state_dir/$state_key.turn$turn.md"
fi
mkdir -p "$(dirname "$out_file")"
jq -j '.choices[0].message.content' "$resp" >"$out_file"
printf '%s\n' "$turn" >"$turn_file"

resp_bytes="$(wc -c <"$out_file" | tr -d ' ')"
log "ok: turn $turn, $resp_bytes bytes -> $out_file"

if [ -n "${GITHUB_OUTPUT:-}" ]; then
	# Step outputs are capped at 1 MB; the file always holds the full text.
	if [ "$resp_bytes" -gt 900000 ]; then
		warn "response is $resp_bytes bytes; the response output is truncated, read response-file instead"
		set_output response "$(head -c 900000 "$out_file")"
	else
		set_output response "$(cat "$out_file")"
	fi
	set_output response-file "$out_file"
	set_output session-id "$session"
	set_output turn "$turn"
	set_output error ""
else
	cat "$out_file"
	printf '\n'
fi
