package server

import (
	"context"
	"crypto/tls"
	"fmt"
	"strings"
	"sync"

	"github.com/caddyserver/certmagic"
	"github.com/libdns/digitalocean"
)

// dnsACME wraps a certmagic.Config configured for DNS-01 challenges via a
// libdns provider (currently DigitalOcean).
//
// It supports both:
//   - Pre-issuance of an explicit list of hosts (AXR_ACME_DOMAINS), e.g.
//     "*.router.com,router.com".
//   - On-demand issuance for any (sub-)host under BaseDomain — covers
//     multi-level subdomains like "api.foo.router.com" that a single
//     wildcard cert cannot.
//
// On-demand issuance is limited to BaseDomain itself and hosts of services
// that have registered, to avoid being weaponized to issue arbitrary certs.
type dnsACME struct {
	// cfg serves handshakes and issues on demand. managedCfg shares its cache
	// and issuer but has no OnDemand, which would turn explicit management and
	// background renewal into no-ops.
	cfg        *certmagic.Config
	managedCfg *certmagic.Config
	cache      *certmagic.Cache
	managed    []string

	startOnce sync.Once
}

func newDNSACME(c *Config, reg *Registry) (*dnsACME, *tls.Config, error) {
	provider, err := buildLibdnsProvider(c)
	if err != nil {
		return nil, nil, err
	}

	storage := &certmagic.FileStorage{Path: c.TLS.DNSCache}
	var managedCfg *certmagic.Config
	cache := certmagic.NewCache(certmagic.CacheOptions{
		GetConfigForCert: func(certmagic.Certificate) (*certmagic.Config, error) {
			return managedCfg, nil
		},
	})
	managedCfg = certmagic.New(cache, certmagic.Config{Storage: storage})
	managedCfg.Issuers = []certmagic.Issuer{newDNSIssuer(c, managedCfg, provider)}
	cmCfg := certmagic.New(cache, certmagic.Config{Storage: storage})
	cmCfg.Issuers = []certmagic.Issuer{newDNSIssuer(c, cmCfg, provider)}

	base := strings.ToLower(c.BaseDomain)
	cmCfg.OnDemand = &certmagic.OnDemandConfig{
		DecisionFunc: func(ctx context.Context, name string) error {
			n := strings.ToLower(name)
			// Gated on registered services so that probing made-up names
			// can't burn the Let's Encrypt quota.
			svc := extractService(n, base)
			if n == base || svc == "www" || (svc != "" && reg.HasService(svc)) {
				return nil
			}
			return fmt.Errorf("name %q not allowed by router base %q", name, base)
		},
	}

	return &dnsACME{
		cfg:        cmCfg,
		managedCfg: managedCfg,
		cache:      cache,
		managed:    c.TLS.DNSManagedHosts,
	}, cmCfg.TLSConfig(), nil
}

// start triggers any pre-issuance and lets certmagic begin its renewal loop.
// Safe to call multiple times.
func (d *dnsACME) start(ctx context.Context) error {
	var err error
	d.startOnce.Do(func() {
		if len(d.managed) > 0 {
			err = d.managedCfg.ManageAsync(ctx, d.managed)
		}
	})
	return err
}

// covers reports whether a cached cert, wildcards included, can serve host.
func (d *dnsACME) covers(host string) bool {
	return len(d.cache.AllMatchingCertificates(host)) > 0
}

// newDNSIssuer builds the Let's Encrypt DNS-01 issuer for cmCfg.
func newDNSIssuer(c *Config, cmCfg *certmagic.Config, provider certmagic.DNSProvider) certmagic.Issuer {
	caURL := certmagic.LetsEncryptProductionCA
	if c.TLS.DNSStaging {
		caURL = certmagic.LetsEncryptStagingCA
	}

	return certmagic.NewACMEIssuer(cmCfg, certmagic.ACMEIssuer{
		CA:     caURL,
		Email:  c.TLS.DNSEmail,
		Agreed: true,
		DNS01Solver: &certmagic.DNS01Solver{
			DNSManager: certmagic.DNSManager{
				DNSProvider: provider,
			},
		},
	})
}

// buildLibdnsProvider returns the libdns provider implementation matching
// AXR_DNS_PROVIDER. New providers can be added with one extra case here and
// one extra import.
func buildLibdnsProvider(c *Config) (certmagic.DNSProvider, error) {
	switch strings.ToLower(c.TLS.DNSProvider) {
	case "digitalocean":
		return &digitalocean.Provider{APIToken: c.TLS.DigitalOceanToken}, nil
	default:
		return nil, fmt.Errorf("unsupported DNS provider %q", c.TLS.DNSProvider)
	}
}
