package main

import (
	"fmt"
	"net/url"
	"strings"

	"github.com/chimera/chimera/internal/discover"
)

// Gateway discovery lives in internal/discover so the one-shot client
// (chimera-ask / `chimera ask`) finds gateways exactly the way the TUI does.
// These aliases keep the TUI's call sites and tests unchanged.

type backend = discover.Backend

var (
	normalizeBase      = discover.NormalizeBase
	canonicalKey       = discover.CanonicalKey
	probeTargets       = discover.ProbeTargets
	scan               = discover.Scan
	probe              = discover.Probe
	healthURL          = discover.HealthURL
	providerFor        = discover.ProviderFor
	servesModel        = discover.ServesModel
	resolveStartup     = discover.ResolveStartup
	preferred          = discover.Preferred
	defaultProbeClient = discover.DefaultProbeClient
)

// resolveTarget picks the backend a /use argument refers to. It accepts a
// provider name ("deepseek"), a port ("8010") or a base URL.
func resolveTarget(list []backend, arg string) (backend, error) {
	arg = strings.TrimSpace(strings.ToLower(arg))
	if arg == "" {
		return backend{}, fmt.Errorf("usage: /use <provider|port|url>")
	}
	var up []backend
	for _, b := range list {
		if b.Up {
			up = append(up, b)
		}
	}
	if len(up) == 0 {
		return backend{}, fmt.Errorf("no gateway answered — start one with: chimera up deepseek")
	}
	for _, b := range up {
		if strings.EqualFold(b.Provider, arg) {
			return b, nil
		}
	}
	for _, b := range up {
		// Parse rather than substring-match: httptest URLs carry no path suffix,
		// and ":8010/" would miss them.
		if u, err := url.Parse(normalizeBase(b.BaseURL)); err == nil && u.Port() == arg {
			return b, nil
		}
	}
	for _, b := range up {
		if canonicalKey(b.BaseURL) == canonicalKey(arg) || servesModel(b, arg) {
			return b, nil
		}
	}
	var names []string
	for _, b := range up {
		names = append(names, b.Provider+" ("+b.BaseURL+")")
	}
	return backend{}, fmt.Errorf("%q is not a live backend\n  live: %s", arg, strings.Join(names, ", "))
}

// renderBackends formats the list for the transcript.
func renderBackends(list []backend, current string) string {
	want := canonicalKey(current)
	var b strings.Builder
	for _, bk := range list {
		mark := "  "
		if want != "" && canonicalKey(bk.BaseURL) == want {
			mark = "→ "
		}
		if bk.Up {
			name := bk.Provider
			if name == "" {
				name = "gateway"
			}
			what := bk.Model
			if what == "" {
				what = bk.Note
			}
			fmt.Fprintf(&b, "%s%-10s %-32s %s", mark, name, bk.BaseURL, what)
		} else {
			fmt.Fprintf(&b, "%s%-10s %-32s %s", mark, "—", bk.BaseURL, bk.Err)
		}
		b.WriteString("\n")
	}
	return strings.TrimRight(b.String(), "\n")
}
