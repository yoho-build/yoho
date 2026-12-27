package config

import (
	"strings"
	"testing"
)

func TestValidateProxyClientTimeouts(t *testing.T) {
	strp := func(s string) *string { return &s }
	base := func() *Config {
		return &Config{
			App:          "shop",
			Servers:      map[string]Server{"s1": {SSH: "u@h"}},
			Destinations: map[string]Destination{"production": {Servers: []string{"s1"}}},
		}
	}

	t.Run("valid durations including zero", func(t *testing.T) {
		c := base()
		c.Proxy.ReadHeaderTimeout = strp("15s")
		c.Proxy.IdleTimeout = strp("120s")
		c.Proxy.RequestBodyTimeout = strp("0")
		c.Destinations["production"] = Destination{
			Servers: []string{"s1"},
			Proxy:   &ProxyConfig{IdleTimeout: strp("0s")},
		}
		if errs := Validate(c); len(errs) != 0 {
			t.Fatalf("unexpected validation errors: %v", errs)
		}
	})

	for _, tc := range []struct {
		name string
		val  string
	}{
		{"empty", ""},
		{"whitespace", "   "},
		{"negative", "-5s"},
		{"invalid", "120"},
	} {
		t.Run("top-level "+tc.name, func(t *testing.T) {
			c := base()
			c.Proxy.IdleTimeout = strp(tc.val)
			errs := Validate(c)
			if len(errs) != 1 || !strings.Contains(errs[0].Error(), "proxy.idle_timeout") {
				t.Fatalf("got %v, want error naming proxy.idle_timeout", errs)
			}
		})
		t.Run("destination "+tc.name, func(t *testing.T) {
			c := base()
			c.Destinations["production"] = Destination{
				Servers: []string{"s1"},
				Proxy:   &ProxyConfig{RequestBodyTimeout: strp(tc.val)},
			}
			errs := Validate(c)
			if len(errs) != 1 || !strings.Contains(errs[0].Error(), "destinations.production.proxy.request_body_timeout") {
				t.Fatalf("got %v, want error naming destinations.production.proxy.request_body_timeout", errs)
			}
		})
	}

	t.Run("rejects timeouts with kamal-proxy < v0.10.2", func(t *testing.T) {
		c := base()
		c.Proxy.Image = "basecamp/kamal-proxy:v0.10.1"
		c.Proxy.IdleTimeout = strp("120s")
		errs := Validate(c)
		if len(errs) != 1 || !strings.Contains(errs[0].Error(), "v0.10.2") {
			t.Fatalf("got %v, want error naming v0.10.2", errs)
		}
		// Destination inheriting an old top-level proxy.image also fails.
		c2 := base()
		c2.Proxy.Image = "basecamp/kamal-proxy:v0.10.1"
		c2.Destinations["production"] = Destination{
			Servers: []string{"s1"},
			Proxy:   &ProxyConfig{IdleTimeout: strp("120s")},
		}
		errs2 := Validate(c2)
		if len(errs2) != 1 || !strings.Contains(errs2[0].Error(), "v0.10.2") {
			t.Fatalf("inherited image got %v, want error naming v0.10.2", errs2)
		}
		// v0.10.2 is allowed.
		c3 := base()
		c3.Proxy.Image = "basecamp/kamal-proxy:v0.10.2"
		c3.Proxy.IdleTimeout = strp("120s")
		if errs3 := Validate(c3); len(errs3) != 0 {
			t.Fatalf("v0.10.2 unexpectedly rejected: %v", errs3)
		}
	})

	t.Run("rejects timeouts with proxy.kind caddy and merges timeouts", func(t *testing.T) {
		c := base()
		c.Proxy.Kind = "caddy"
		c.Proxy.IdleTimeout = strp("120s")
		if errs := Validate(c); len(errs) != 1 || !strings.Contains(errs[0].Error(), "only supported by kamal-proxy") {
			t.Fatalf("caddy top-level timeout got %v", errs)
		}
		// Destination-level kind: caddy with top-level timeout also fails.
		c2 := base()
		c2.Proxy.ReadHeaderTimeout = strp("15s")
		c2.Destinations["production"] = Destination{
			Servers: []string{"s1"},
			Proxy:   &ProxyConfig{Kind: "caddy"},
		}
		if errs := Validate(c2); len(errs) != 1 || !strings.Contains(errs[0].Error(), "only supported by kamal-proxy") {
			t.Fatalf("destination caddy with top-level timeout got %v", errs)
		}
		// MergeProxy preserves client timeouts.
		merged := MergeProxy(
			ProxyConfig{ReadHeaderTimeout: strp("10s"), IdleTimeout: strp("60s")},
			&ProxyConfig{IdleTimeout: strp("120s"), RequestBodyTimeout: strp("30s")},
		)
		if merged.ReadHeaderTimeout == nil || *merged.ReadHeaderTimeout != "10s" ||
			merged.IdleTimeout == nil || *merged.IdleTimeout != "120s" ||
			merged.RequestBodyTimeout == nil || *merged.RequestBodyTimeout != "30s" {
			t.Fatalf("MergeProxy lost timeouts: %+v", merged)
		}
	})
}
