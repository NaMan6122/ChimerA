package discover

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"sync"
)

// LocalPortLo and LocalPortHi bound the ports `chimera up` hands out, and so
// the ports every client scans when it was not told where to go.
const (
	LocalPortLo = 8000
	LocalPortHi = 8011
)

// PortRange lists lo..hi inclusive.
func PortRange(lo, hi int) []int {
	out := make([]int, 0, hi-lo+1)
	for p := lo; p <= hi; p++ {
		out = append(out, p)
	}
	return out
}

// LocalTargets is the default scan: http://localhost:<port>/v1 for every port
// `chimera up` can hand out, in port order.
func LocalTargets() []string {
	return ProbeTargets("", PortRange(LocalPortLo, LocalPortHi))
}

// Info is what a Chimera gateway says about itself on GET / — the one path
// that is neither authenticated nor rate limited and still names the
// provider(s) behind it.
type Info struct {
	BaseURL   string
	Version   string
	Providers []string // one entry for a single gateway, several for a pool
}

// Serves reports whether the gateway routes a model id or provider name to a
// provider it actually has. It mirrors the gateway's own routing: an exact
// chimera-<provider> id, or a model string that contains the provider name.
func (i Info) Serves(model string) bool {
	m := strings.ToLower(strings.TrimSpace(model))
	if m == "" {
		return true
	}
	for _, p := range i.Providers {
		if m == p || m == "chimera-"+p || strings.Contains(m, p) {
			return true
		}
	}
	return false
}

// DefaultModel is the model id a request should carry when the caller named
// none: the single provider's id, or "" for a pool (which routes "" to its
// own default).
func (i Info) DefaultModel() string {
	if len(i.Providers) == 1 {
		return "chimera-" + i.Providers[0]
	}
	return ""
}

// Identify asks one address what it is, via GET <mount>/.
//
// Discovery through /v1/models (Scan) spends the gateway's global rate-limit
// token — burst 1 per RATE_LIMIT_SECONDS — so a one-shot client that scans
// with it and then immediately posts its turn gets a 429 for its trouble and
// waits ~2 s to retry. GET / sits outside the limiter and still names the
// provider, which is everything a one-shot client needs. ok is false for
// anything that is not a Chimera gateway (or not listening); callers fall back
// to Scan for those.
func Identify(client *http.Client, base string) (Info, bool) {
	n := NormalizeBase(base)
	root := strings.TrimSuffix(HealthURL(n), "health")
	if root == "" {
		return Info{}, false
	}
	resp, err := client.Get(root)
	if err != nil {
		return Info{}, false
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<16))
	if resp.StatusCode != http.StatusOK {
		return Info{}, false
	}
	var out struct {
		Name     string `json:"name"`
		Version  string `json:"version"`
		Provider string `json:"provider"`
	}
	if json.Unmarshal(raw, &out) != nil || !strings.Contains(strings.ToLower(out.Name), "chimera") {
		return Info{}, false
	}
	info := Info{BaseURL: n, Version: out.Version}
	prov := strings.TrimPrefix(strings.ToLower(strings.TrimSpace(out.Provider)), "pool:")
	for _, p := range strings.Split(prov, ",") {
		if p = strings.TrimSpace(p); p != "" {
			info.Providers = append(info.Providers, p)
		}
	}
	return info, true
}

// IdentifyAll runs Identify over every target in parallel and returns the
// gateways that answered, in target order (so port order for LocalTargets).
func IdentifyAll(client *http.Client, targets []string) []Info {
	type hit struct {
		idx  int
		info Info
	}
	var (
		mu   sync.Mutex
		wg   sync.WaitGroup
		hits []hit
	)
	for i, t := range targets {
		wg.Add(1)
		go func(i int, t string) {
			defer wg.Done()
			if info, ok := Identify(client, t); ok {
				mu.Lock()
				hits = append(hits, hit{i, info})
				mu.Unlock()
			}
		}(i, t)
	}
	wg.Wait()
	sort.Slice(hits, func(a, b int) bool { return hits[a].idx < hits[b].idx })
	out := make([]Info, 0, len(hits))
	for _, h := range hits {
		out = append(out, h.info)
	}
	return out
}

// PickInfo chooses the gateway for a model (or for "" — whatever is first).
// Port order is the tie-break: deterministic, and what `chimera up` hands out
// first is what a script most likely meant.
func PickInfo(list []Info, model string) (Info, error) {
	if len(list) == 0 {
		return Info{}, fmt.Errorf("no chimera gateway identified itself")
	}
	for _, i := range list {
		if i.Serves(model) {
			return i, nil
		}
	}
	names := make([]string, 0, len(list))
	for _, i := range list {
		names = append(names, strings.Join(i.Providers, "+")+" ("+i.BaseURL+")")
	}
	return Info{}, fmt.Errorf("no live gateway serves %q\n  live: %s\n  start one:  chimera up %s",
		model, strings.Join(names, ", "), strings.TrimPrefix(strings.ToLower(model), "chimera-"))
}
