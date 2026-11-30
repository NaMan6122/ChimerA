#!/usr/bin/env python3
"""
DEPRECATED — superseded by `chimera canary`. This file is now a thin wrapper.

The original probe hard-coded three providers (chatgpt, deepseek, qwen) and
silently skipped the other five browserless transports, so "all healthy" could
mean "3 of 8 checked". `chimera canary` drives every registered transport
in-process (no gateway needed), sends one real minimal turn, and classifies
each outcome into a fixed vocabulary:

  ok, session_expired, protocol_drift, entitlement, waf_challenge,
  rate_limited, unreachable, no_session

Usage (old flags are mapped where they still mean something):
  python3 scripts/provider_assessment.py                       # chimera canary all
  python3 scripts/provider_assessment.py --provider deepseek   # chimera canary deepseek
  python3 scripts/provider_assessment.py --json out.json       # chimera canary --json > out.json
  python3 scripts/provider_assessment.py --turns 2             # chimera canary --continuity

--gateway and --token are ignored: the canary does not go through a gateway
(use `chimera smoke` to test a running one).

Binary lookup: $CHIMERA_BIN, then `chimera` on PATH, then `go run ./cmd/chimera`
from the repository root.

Exit code is the canary's: 0 when every probed provider is ok, 1 otherwise.
"""
import argparse
import os
import shutil
import subprocess
import sys

REPO_ROOT = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))


def chimera_cmd():
    explicit = os.environ.get("CHIMERA_BIN")
    if explicit:
        return [explicit]
    found = shutil.which("chimera")
    if found:
        return [found]
    if shutil.which("go"):
        return ["go", "run", "./cmd/chimera"]
    sys.stderr.write("chimera not found: install it, set CHIMERA_BIN, or run from a checkout with Go installed\n")
    sys.exit(2)


def main():
    ap = argparse.ArgumentParser(description="DEPRECATED: forwards to `chimera canary`")
    ap.add_argument("--provider", nargs="*", default=None, help="providers to probe (default: all)")
    ap.add_argument("--gateway", help="ignored (the canary runs in-process)")
    ap.add_argument("--token", help="ignored (the canary runs in-process)")
    ap.add_argument("--turns", type=int, default=1, help=">=2 adds the continuity check")
    ap.add_argument("--json", metavar="PATH", help="write the canary's JSON report to PATH")
    args = ap.parse_args()

    sys.stderr.write("provider_assessment.py is deprecated; running `chimera canary` instead.\n")
    if args.gateway or args.token:
        sys.stderr.write("  (--gateway/--token ignored: the canary does not use a gateway; see `chimera smoke`)\n")

    targets = args.provider or ["all"]
    worst = 0
    for target in targets:
        cmd = chimera_cmd() + ["canary", target]
        if args.turns >= 2:
            cmd.append("--continuity")
        if args.json:
            cmd.append("--json")
            with open(args.json if len(targets) == 1 else f"{args.json}.{target}", "w", encoding="utf-8") as out:
                rc = subprocess.call(cmd, cwd=REPO_ROOT, stdout=out)
        else:
            rc = subprocess.call(cmd, cwd=REPO_ROOT)
        worst = max(worst, rc)
    sys.exit(worst)


if __name__ == "__main__":
    main()
