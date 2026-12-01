package server

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/caddyserver/certmagic"
)

// wildcardZone publishes opted-in services at "<service>.<domain>", all behind
// one "*.<domain>" certificate obtained via DNS-01. It runs next to whatever
// TLS mode serves the regular "<service>.<base>" hosts and does not affect
// them.
type wildcardZone struct {
	domain   string // e.g. "wc.router.com"
	reserved string // service name that would shadow the zone; "" if none
	cfg      *certmagic.Config
	certs    *certIssuer // tracks state only; certmagic does the issuing
}

// newWildcardZone returns nil when AXR_TLS_WILDCARD is off.
func newWildcardZone(c *Config) (*wildcardZone, error) {
	if !c.TLS.Wildcard {
		return nil, nil
	}
	provider, err := buildLibdnsProvider(c)
	if err != nil {
		return nil, err
	}

	z := &wildcardZone{domain: c.TLS.WildcardDomain}
	if label, ok := strings.CutSuffix(z.domain, "."+strings.ToLower(c.BaseDomain)); ok {
		z.reserved = label[strings.LastIndexByte(label, '.')+1:]
	}

	// Must return the config that owns this cache: certmagic refuses to renew
	// through any other one.
	cache := certmagic.NewCache(certmagic.CacheOptions{
		GetConfigForCert: func(certmagic.Certificate) (*certmagic.Config, error) {
			return z.cfg, nil
		},
	})
	// OnDemand stays nil: with it set certmagic defers ManageAsync and would
	// issue one cert per host instead of the wildcard.
	z.cfg = certmagic.New(cache, certmagic.Config{
		Storage: &certmagic.FileStorage{Path: c.TLS.DNSCache},
		OnEvent: z.onCertEvent,
	})
	z.cfg.Issuers = []certmagic.Issuer{newDNSIssuer(c, z.cfg, provider)}

	z.certs = &certIssuer{states: map[string]*IssuanceState{
		z.certName(): {
			Host:        z.certName(),
			Status:      IssuancePending,
			StartedAtMs: time.Now().UnixMilli(),
		},
	}}
	return z, nil
}

func (z *wildcardZone) certName() string { return "*." + z.domain }

// start loads the cert from storage or begins issuing it, and keeps it renewed
// until ctx is done. Failed issuance is retried with backoff by certmagic.
func (z *wildcardZone) start(ctx context.Context) error {
	return z.cfg.ManageAsync(ctx, []string{z.certName()})
}

// onCertEvent mirrors certmagic events into the issuance state. "Ready" keys on
// the cert entering the cache, which covers both fresh issuance and loading
// from disk. Failed renewals are ignored: the current cert is still served.
func (z *wildcardZone) onCertEvent(_ context.Context, event string, data map[string]any) error {
	switch event {
	case "cached_managed_cert":
		z.setState(IssuanceReady, "")
	case "cert_failed":
		if renewal, _ := data["renewal"].(bool); renewal {
			return nil
		}
		err, _ := data["error"].(error)
		if err == nil {
			err = errors.New("certificate issuance failed")
		}
		z.setState(IssuanceError, err.Error())
	}
	return nil
}

func (z *wildcardZone) setState(st IssuanceStatus, msg string) {
	z.certs.mu.Lock()
	defer z.certs.mu.Unlock()
	s := z.certs.states[z.certName()]
	s.Status, s.Error, s.DoneAtMs = st, msg, time.Now().UnixMilli()
}

// hostFor is the public host of a service. It doubles as the registry key:
// service names cannot contain dots, so "foo" and "foo.wc.router.com" never
// collide and may be held by different clients.
func (z *wildcardZone) hostFor(service string) string { return service + "." + z.domain }

// contains reports whether host is the zone itself or anything below it.
func (z *wildcardZone) contains(host string) bool {
	host = strings.ToLower(strings.TrimSuffix(host, "."))
	return host == z.domain || strings.HasSuffix(host, "."+z.domain)
}

// wrapTLS serves zone hosts from the wildcard and leaves every other SNI to
// base. A wildcard spans one label, so deeper names fail the handshake.
func (z *wildcardZone) wrapTLS(base *tls.Config) *tls.Config {
	out := base.Clone()
	out.GetCertificate = func(h *tls.ClientHelloInfo) (*tls.Certificate, error) {
		if z.contains(h.ServerName) {
			return z.cfg.GetCertificate(h)
		}
		if base.GetCertificate != nil {
			return base.GetCertificate(h)
		}
		return nil, nil // fall back to base.Certificates
	}
	return out
}

// validateWildcard normalizes and checks the wildcard settings.
func (c *Config) validateWildcard() error {
	if !c.TLS.Wildcard {
		return nil
	}
	if c.TLS.WildcardDomain == "" {
		c.TLS.WildcardDomain = "wc." + c.BaseDomain
	}
	d := strings.ToLower(strings.Trim(strings.TrimPrefix(strings.TrimSpace(c.TLS.WildcardDomain), "*."), "."))
	c.TLS.WildcardDomain = d
	// The zone must not swallow the apex or the regular service hosts.
	if d == c.BaseDomain || strings.HasSuffix(c.BaseDomain, "."+d) {
		return fmt.Errorf("AXR_WILDCARD_DOMAIN=%q must not contain AXR_BASE_DOMAIN=%q", d, c.BaseDomain)
	}
	if c.TLS.Mode == TLSOff || c.PublicTLSAddr == "" {
		return fmt.Errorf("AXR_TLS_WILDCARD=true requires AXR_PUBLIC_TLS_ADDR and AXR_TLS_MODE other than off")
	}
	return c.validateDNSProvider("AXR_TLS_WILDCARD=true")
}
