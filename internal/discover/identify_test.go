package discover

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
)

func rootServer(t *testing.T, body string) *httptest.Server {
	t.Helper()
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			http.NotFound(w, r)
			return
		}
		fmt.Fprint(w, body)
	}))
	t.Cleanup(s.Close)
	return s
}

func TestIdentifyReadsSingleAndPooledGateways(t *testing.T) {
	single := rootServer(t, `{"name":"Chimera Gateway","version":"v1","provider":"deepseek"}`)
	pool := rootServer(t, `{"name":"Chimera Gateway","version":"v1","provider":"pool:chatgpt,kimi"}`)
	other := rootServer(t, `{"name":"something else"}`)
	c := DefaultProbeClient()

	info, ok := Identify(c, single.URL)
	if !ok || len(info.Providers) != 1 || info.DefaultModel() != "chimera-deepseek" || info.BaseURL != single.URL+"/v1" {
		t.Fatalf("single: %+v %v", info, ok)
	}
	info, ok = Identify(c, pool.URL+"/v1")
	if !ok || len(info.Providers) != 2 || info.DefaultModel() != "" {
		t.Fatalf("pool: %+v %v", info, ok)
	}
	if !info.Serves("chimera-kimi") || !info.Serves("kimi") || info.Serves("chimera-grok") {
		t.Fatalf("pool Serves wrong: %+v", info)
	}
	if _, ok := Identify(c, other.URL); ok {
		t.Fatal("a non-chimera server identified as a gateway")
	}

	list := IdentifyAll(c, []string{other.URL, pool.URL, single.URL})
	if len(list) != 2 || list[0].BaseURL != pool.URL+"/v1" {
		t.Fatalf("IdentifyAll order: %+v", list)
	}
	got, err := PickInfo(list, "deepseek")
	if err != nil || got.BaseURL != single.URL+"/v1" {
		t.Fatalf("PickInfo deepseek: %+v %v", got, err)
	}
	if _, err := PickInfo(list, "grok"); err == nil {
		t.Fatal("PickInfo found a provider nobody serves")
	}
}
