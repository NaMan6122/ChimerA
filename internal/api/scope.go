package api

import (
	"fmt"
	"net"
	"strconv"
	"strings"

	"github.com/chimera/chimera/internal/auth"
	"github.com/chimera/chimera/internal/providers"
)

// Tenant scoping of upstream conversations.
//
// A client-chosen X-Session-Id is a name, not a capability: two tenants of one
// gateway (a shared CI relay is the common case) can easily pick the same one
// ("review", "gha-<run_id>-…"), and a tenant who learns another's id must not
// be able to continue — and so read back — that conversation. Every key a
// provider sees is therefore derived from the authenticated tenant, never from
// the client string alone.

// tenantScope is the namespace for a tenant's upstream conversations on one
// provider: the tenant name, plus a generation suffix once that tenant has
// issued a tenant-scoped refresh for the provider (see handleRefresh), so its
// later turns land in fresh upstream conversations without disturbing anyone
// else's.
func (s *Server) tenantScope(tenant, providerName string) string {
	s.convMu.Lock()
	gen := s.tenantGen[genKey(tenant, providerName)]
	s.convMu.Unlock()
	if gen == 0 {
		return tenant
	}
	return tenant + "#" + strconv.FormatUint(gen, 10)
}

// sessionThread maps a client session id to the thread key the provider keys
// its upstream conversation on. The scope is quoted, so it is self-delimiting:
// no choice of session id (header or the free-form `user` field) can
// reproduce another tenant's key.
func (s *Server) sessionThread(tenant, providerName, sessionID string) string {
	return "s:" + strconv.Quote(s.tenantScope(tenant, providerName)) + ":" + sessionID
}

func genKey(tenant, providerName string) string { return tenant + "\x00" + providerName }

// bumpTenantGen starts a new conversation generation for tenant on providerName.
func (s *Server) bumpTenantGen(tenant, providerName string) uint64 {
	s.convMu.Lock()
	defer s.convMu.Unlock()
	if s.tenantGen == nil {
		s.tenantGen = map[string]uint64{}
	}
	k := genKey(tenant, providerName)
	s.tenantGen[k]++
	return s.tenantGen[k]
}

// forgetConversations drops stateless-continuation tracking for providerName
// after its upstream state was reset. Without this the next re-sent history
// would still be recognised as a continuation and only its delta would reach a
// conversation that no longer holds the prefix.
func (s *Server) forgetConversations(providerName string) {
	s.convMu.Lock()
	defer s.convMu.Unlock()
	mark := "|" + providerName + "|"
	for k := range s.convSeen {
		if strings.Contains(k, mark) {
			delete(s.convSeen, k)
		}
	}
}

// tenantScopedRefresh reports whether a refresh from tenant must stay within
// that tenant. On a multi-tenant gateway a browserless provider's NewChat
// clears every tenant's conversation table, so a non-operator tenant gets a
// new generation of its own threads instead. The operator (API_TOKEN, tenant
// "default") and single-tenant gateways keep the global reset. DOM transports
// drive one shared page and offer no per-conversation isolation to protect.
func (s *Server) tenantScopedRefresh(tenant string, p providers.Provider) bool {
	if tenant == auth.DefaultTenant || s.keys.TenantCount() < 2 {
		return false
	}
	b, ok := p.(providers.Browserless)
	return ok && b.Browserless()
}

// isLoopbackHost reports whether a listen host only accepts local connections.
// An empty host binds every interface.
func isLoopbackHost(host string) bool {
	h := strings.Trim(strings.TrimSpace(host), "[]")
	if strings.EqualFold(h, "localhost") {
		return true
	}
	ip := net.ParseIP(h)
	return ip != nil && ip.IsLoopback()
}

// wellKnownToken is the example API_TOKEN in .env.example and every doc
// snippet; on a reachable gateway it is a published password.
const wellKnownToken = "chimera"

// ExposureWarning returns a startup warning when the gateway listens beyond
// loopback with authentication disabled or with the documented example token,
// and "" otherwise. Anyone who can reach such a port drives the logged-in
// subscriptions behind it.
func ExposureWarning(host string, keys *auth.Keys) string {
	if isLoopbackHost(host) {
		return ""
	}
	shown := host
	if strings.TrimSpace(shown) == "" {
		shown = "all interfaces"
	}
	const fix = "Set API_TOKEN (or API_TOKENS for per-client keys) to a random value such as `openssl rand -hex 32`, " +
		"or bind API_HOST=127.0.0.1 and expose it through an authenticated tunnel (docs/CI.md)"
	switch {
	case keys.IsOpen():
		return fmt.Sprintf("API_HOST=%s is reachable beyond this machine and neither API_TOKEN nor API_TOKENS is set: "+
			"anyone who can reach the port can use your logged-in subscriptions. %s", shown, fix)
	case keys.Accepts(wellKnownToken):
		return fmt.Sprintf("API_HOST=%s is reachable beyond this machine and the example token %q from the docs is accepted: "+
			"anyone who has read them can use your logged-in subscriptions. %s", shown, wellKnownToken, fix)
	}
	return ""
}
