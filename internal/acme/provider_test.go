package acme

import (
	"context"
	"testing"
)

func TestDNSProviderPresentCleanUp(t *testing.T) {
	const (
		domain  = "example.com"
		keyAuth = "test-key-authorization"
		fqdn    = "_acme-challenge.example.com."
		// RFC 8555 section 8.4: base64url of the SHA-256 digest of keyAuth.
		value = "mbenncGHIn0sm4qHN3JHrQs13yA9W9ucCCf61tHdU4o"
	)

	ctx := context.Background()
	cs := NewChallengeStore()
	provider := &dnsProvider{challenge: cs}

	t.Setenv("LEGO_DISABLE_CNAME_SUPPORT", "true")

	if err := provider.Present(ctx, domain, "token", keyAuth); err != nil {
		t.Fatalf("Present: %v", err)
	}

	vals := cs.GetTXT(fqdn)
	if len(vals) != 1 || vals[0] != value {
		t.Fatalf("after Present: GetTXT(%q) = %v, want [%q]", fqdn, vals, value)
	}

	if err := provider.CleanUp(ctx, domain, "token", keyAuth); err != nil {
		t.Fatalf("CleanUp: %v", err)
	}

	if vals := cs.GetTXT(fqdn); len(vals) != 0 {
		t.Errorf("after CleanUp: GetTXT(%q) = %v, want empty", fqdn, vals)
	}
}
