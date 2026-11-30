#!/bin/sh
# chimera.sh — a one-file Chimera client: POSIX sh + curl (jq if present).
# For machines where you can't install anything:
#   curl -fsSLo chimera.sh https://raw.githubusercontent.com/NaMan6122/ChimerA/main/scripts/chimera.sh
#
#   git diff | sh chimera.sh "review this"        piped stdin = context
#   sh chimera.sh -s review-42 "and the tests?"   named session = same upstream chat
#   sh chimera.sh -m chimera-deepseek -n -s r42 "start over"
#
# env: CHIMERA_BASE_URL (default http://localhost:8000/v1), CHIMERA_TOKEN or
#      API_TOKEN (default "chimera"), CHIMERA_MODEL, CHIMERA_TIMEOUT (300 s).
# exit: 0 ok · 1 provider/gateway error · 2 usage · 3 no gateway reachable
# Only the new message is ever sent: X-Session-Id pins the conversation upstream.
set -u

die() { code=$1; shift; printf 'chimera.sh: %s\n' "$*" >&2; exit "$code"; }
usage() {
  cat >&2 <<'EOF'
usage: chimera.sh [-s NAME] [-n] [-m MODEL] [-t SECS] [--base-url URL] [--token T]
                  [--no-stdin] [prompt...]
  piped stdin is attached as context; -s NAME continues one upstream
  conversation across runs (-n starts NAME over). Answer on stdout.
  exit: 0 ok · 1 provider/gateway error · 2 usage · 3 no gateway reachable
EOF
  exit "${1:-2}"
}

base=${CHIMERA_BASE_URL:-http://localhost:8000/v1}
token=${CHIMERA_TOKEN:-${API_TOKEN:-chimera}}
model=${CHIMERA_MODEL:-}
timeout=${CHIMERA_TIMEOUT:-300}
name='' fresh=0 readin=1 prompt=''
while [ $# -gt 0 ]; do
  case $1 in
    -s|--session) [ $# -ge 2 ] || usage; name=$2; shift ;;
    -m|--model) [ $# -ge 2 ] || usage; model=$2; shift ;;
    -t|--timeout) [ $# -ge 2 ] || usage; timeout=$2; shift ;;
    --base-url) [ $# -ge 2 ] || usage; base=$2; shift ;;
    --token) [ $# -ge 2 ] || usage; token=$2; shift ;;
    -n|--new) fresh=1 ;;
    --no-stdin) readin=0 ;;
    -h|--help) usage 0 ;;
    --) shift; prompt="$prompt${prompt:+ }$*"; break ;;
    -*) usage ;;
    *) prompt="$prompt${prompt:+ }$1" ;;
  esac
  shift
done
command -v curl >/dev/null 2>&1 || die 2 "curl is required"
case $base in *://*) ;; *) base="http://$base" ;; esac
base=${base%/}; case $base in */v1) ;; *) base="$base/v1" ;; esac
jq=''; [ -z "${CHIMERA_NO_JQ:-}" ] && command -v jq >/dev/null 2>&1 && jq=jq

tmp=$(mktemp -d 2>/dev/null || mktemp -d -t chimera) || die 1 "mktemp failed"
trap 'rm -rf "$tmp"' EXIT
trap 'exit 130' HUP INT TERM

# ── message: piped stdin (if any) fenced ahead of the prompt ──────────────
: >"$tmp/ctx"
if [ "$readin" = 1 ] && [ ! -t 0 ]; then cat >"$tmp/ctx"; fi
if grep -q '[^[:space:]]' "$tmp/ctx" 2>/dev/null; then
  if [ -n "$prompt" ]; then
    { printf '```\n'; cat "$tmp/ctx"; printf '\n```\n\n%s' "$prompt"; } >"$tmp/msg"
  else cp "$tmp/ctx" "$tmp/msg"; fi
elif [ -n "$prompt" ]; then printf '%s' "$prompt" >"$tmp/msg"
else usage; fi

# ── session: a name maps to a stable id kept in a one-line file ───────────
rand() { od -An -N4 -tx1 /dev/urandom 2>/dev/null | tr -d ' \n'; }
if [ -n "$name" ]; then
  dir=${XDG_STATE_HOME:-$HOME/.local/state}/chimera/sh-sessions
  key=$(printf '%s' "$name" | tr -c 'A-Za-z0-9._-' '-')
  sid=''; [ "$fresh" = 0 ] && [ -f "$dir/$key" ] && sid=$(cat "$dir/$key")
  if [ -z "$sid" ]; then
    sid="sh-$key-$(rand)"
    { mkdir -p "$dir" && printf '%s\n' "$sid" >"$dir/$key"; } 2>/dev/null ||
      printf 'chimera.sh: warning: cannot save session %s\n' "$name" >&2
  fi
else sid="sh-$(rand)"; fi

# ── request body: one user message, never history ────────────────────────
if [ -n "$jq" ]; then
  jq -Rs --arg m "$model" '{messages:[{role:"user",content:.}],stream:false}
    + (if $m == "" then {} else {model:$m} end)' <"$tmp/msg" >"$tmp/body"
else
  esc() { tr -d '\000-\010\013\014\016-\037' | LC_ALL=C awk 'BEGIN{ORS=""}
    {gsub(/\\/,"\\\\"); gsub(/"/,"\\\""); gsub(/\t/,"\\t"); gsub(/\r/,"\\r");
     if (NR>1) print "\\n"; print}'; }
  { printf '{'; [ -n "$model" ] && printf '"model":"%s",' "$(printf '%s' "$model" | esc)"
    printf '"stream":false,"messages":[{"role":"user","content":"'; esc <"$tmp/msg"; printf '"}]}'
  } >"$tmp/body"
fi

status=$(curl -sS --max-time "$timeout" -o "$tmp/resp" -w '%{http_code}' \
  -H 'Content-Type: application/json' -H "Authorization: Bearer $token" \
  -H "X-Session-Id: $sid" --data-binary @"$tmp/body" "$base/chat/completions")
rc=$?
case $rc in 0) ;; 6|7) die 3 "no gateway reachable at $base (start one: chimera up)" ;;
  28) die 1 "no answer within ${timeout}s" ;; *) die 1 "curl failed (exit $rc)" ;; esac

# ── response: first JSON string under a key (jq, else a small awk decoder) ─
field() { # field <jq-path> <key>
  if [ -n "$jq" ]; then jq -r "$1 // empty" "$tmp/resp" 2>/dev/null; return; fi
  LC_ALL=C awk -v key="\"$2\":\"" 'BEGIN{RS="\001"} {
    i = index($0, key); if (!i) exit; s = substr($0, i + length(key)); n = length(s)
    for (j = 1; j <= n; j++) { c = substr(s, j, 1)
      if (c == "\"") break
      if (c != "\\") { printf "%s", c; continue }
      c = substr(s, ++j, 1)
      if (c == "n") printf "\n"; else if (c == "t") printf "\t"; else if (c == "r") printf "\r"
      else if (c == "b" || c == "f") ; else if (c != "u") printf "%s", c
      else { h = tolower(substr(s, j + 1, 4)); j += 4; v = 0
        for (k = 1; k <= 4; k++) v = v * 16 + index("0123456789abcdef", substr(h, k, 1)) - 1
        if (v < 128) printf "%c", v
        else if (v < 2048) printf "%c%c", 192 + int(v / 64), 128 + v % 64
        else printf "%c%c%c", 224 + int(v / 4096), 128 + int(v / 64) % 64, 128 + v % 64 } } }' "$tmp/resp"
}
if [ "$status" != 200 ]; then
  msg=$(field '.error.message // .error' message); [ -n "$msg" ] || msg=$(head -c 300 "$tmp/resp")
  die 1 "gateway $status: $msg"
fi
answer=$(field '.choices[0].message.content' content)
[ -n "$answer" ] || die 1 "gateway returned no answer: $(head -c 300 "$tmp/resp")"
printf '%s\n' "$answer" | sed -e 's#</\{0,1\}escape>##g'
