package config

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestLockTTLValidationAndResolution(t *testing.T) {
	valid := []struct {
		raw  string
		want time.Duration
		set  bool
	}{
		{"", 0, false},
		{"0", 0, true},
		{"0s", 0, true},
		{"30s", 30 * time.Second, true},
		{"10m", 10 * time.Minute, true},
		{"1h30m", 90 * time.Minute, true},
		{"24h", 24 * time.Hour, true},
	}
	for _, tc := range valid {
		d, set, err := ParseLockTTL(tc.raw)
		if err != nil || d != tc.want || set != tc.set {
			t.Fatalf("ParseLockTTL(%q) = (%s, %t, %v), want (%s, %t, nil)", tc.raw, d, set, err, tc.want, tc.set)
		}
	}

	invalid := []string{"-1m", "1s", "29s", "25h", "30s500ms", "10", " 10m", "10m ", "10m; rm -rf /"}
	for _, raw := range invalid {
		if _, _, err := ParseLockTTL(raw); err == nil {
			t.Fatalf("ParseLockTTL(%q) succeeded, want error", raw)
		}
	}

	cfg := &Config{
		App:     "shop",
		Servers: map[string]Server{"s1": {SSH: "u@h"}},
		Destinations: map[string]Destination{
			"prod":    {Servers: []string{"s1"}},
			"staging": {Servers: []string{"s1"}, LockTTL: "20m"},
			"never":   {Servers: []string{"s1"}, LockTTL: "0"},
		},
	}
	if errs := Validate(cfg); len(errs) != 0 {
		t.Fatalf("Validate: %v", errs)
	}
	if got := cfg.LockTTLDuration("prod"); got != DefaultLockTTL {
		t.Fatalf("default prod TTL = %s, want %s", got, DefaultLockTTL)
	}
	if got := cfg.LockTTLDuration("staging"); got != 20*time.Minute {
		t.Fatalf("staging override = %s, want 20m", got)
	}
	if got := cfg.LockTTLDuration("never"); got != 0 {
		t.Fatalf("never override = %s, want 0", got)
	}

	cfg.LockTTL = "15m"
	if got := cfg.LockTTLDuration("prod"); got != 15*time.Minute {
		t.Fatalf("global override = %s, want 15m", got)
	}
	if got := cfg.LockTTLDuration("never"); got != 0 {
		t.Fatalf("destination 0 must override global 15m, got %s", got)
	}

	// Preview destinations inherit template lock_ttl through PreviewDestination.
	previewDest := PreviewDestination(cfg.Destinations["never"])
	if got := cfg.ResolveLockTTL(previewDest); got != 0 {
		t.Fatalf("preview template lock_ttl: \"0\" lost, got %s", got)
	}
	previewStaging := PreviewDestination(cfg.Destinations["staging"])
	if got := cfg.ResolveLockTTL(previewStaging); got != 20*time.Minute {
		t.Fatalf("preview template lock_ttl: 20m lost, got %s", got)
	}

	// Invalid top-level and per-destination values surface in Validate.
	cfg.LockTTL = "5s"
	d := cfg.Destinations["prod"]
	d.LockTTL = "48h"
	cfg.Destinations["prod"] = d
	errs := Validate(cfg)
	var joined []string
	for _, e := range errs {
		joined = append(joined, e.Error())
	}
	msg := strings.Join(joined, "\n")
	if !strings.Contains(msg, "lock_ttl 5s must be between") || !strings.Contains(msg, "destinations.prod.lock_ttl 48h0m0s must be between") {
		t.Fatalf("Validate errors:\n%s", msg)
	}
}

func TestLockTTLInJSONSchema(t *testing.T) {
	b, err := Schema()
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := json.Unmarshal(b, &doc); err != nil {
		t.Fatal(err)
	}
	raw := string(b)
	if !strings.Contains(raw, `"lock_ttl"`) {
		t.Fatalf("JSON Schema missing lock_ttl")
	}
}
