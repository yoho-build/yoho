package config

import (
	"fmt"
	"strings"
	"time"
)

// Destination lock TTL defaults and bounds.
const (
	DefaultLockTTL = 10 * time.Minute
	MinLockTTL     = 30 * time.Second
	MaxLockTTL     = 24 * time.Hour
)

// ParseLockTTL validates an optional lock_ttl Go duration string.
// Empty string means unset (ok, 0, false). "0" or "0s" explicitly disables
// automatic lock expiry (ok, 0, true). Positive durations must be whole
// seconds between MinLockTTL and MaxLockTTL.
func ParseLockTTL(raw string) (d time.Duration, set bool, err error) {
	if raw == "" {
		return 0, false, nil
	}
	if strings.TrimSpace(raw) != raw {
		return 0, false, fmt.Errorf("lock_ttl %q must not have leading or trailing whitespace", raw)
	}
	d, err = time.ParseDuration(raw)
	if err != nil {
		return 0, false, fmt.Errorf("lock_ttl %q is not a Go duration such as 10m, 20m or 0", raw)
	}
	if d == 0 {
		return 0, true, nil
	}
	if d < 0 {
		return 0, false, fmt.Errorf("lock_ttl %q must not be negative (use 0 to disable automatic expiry)", raw)
	}
	if d%time.Second != 0 {
		return 0, false, fmt.Errorf("lock_ttl %q must be whole seconds (e.g. 30s or 10m)", raw)
	}
	if d < MinLockTTL || d > MaxLockTTL {
		return 0, false, fmt.Errorf("lock_ttl %s must be between %s and %s (or 0 to disable)", d, MinLockTTL, MaxLockTTL)
	}
	return d, true, nil
}

// ResolveLockTTL returns the effective Destination lock TTL for dest:
// dest.LockTTL if set, then c.LockTTL if set, else DefaultLockTTL.
// A returned value of 0 means automatic lock expiry is disabled.
func (c *Config) ResolveLockTTL(dest Destination) time.Duration {
	if d, set, err := ParseLockTTL(dest.LockTTL); err == nil && set {
		return d
	}
	if c != nil {
		if d, set, err := ParseLockTTL(c.LockTTL); err == nil && set {
			return d
		}
	}
	return DefaultLockTTL
}

// LockTTLDuration returns the effective lock TTL for the named Destination in c.
func (c *Config) LockTTLDuration(destName string) time.Duration {
	if c == nil {
		return DefaultLockTTL
	}
	return c.ResolveLockTTL(c.Destinations[destName])
}
