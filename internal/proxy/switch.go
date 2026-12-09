package proxy

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/yoho-build/yoho/internal/config"
	"github.com/yoho-build/yoho/internal/remote"
)

// SwitchFinished reports whether this Server is already the wanted kind and
// running, with no fence, and its live routes equal expected. expected comes
// from the Destination, not from this Server: an empty table is not finished
// while the Destination still has routes.
func SwitchFinished(ctx context.Context, host remote.Host, want Kind, expected []RouteSpec) (bool, error) {
	st, err := Status(ctx, host, config.ProxyConfig{})
	if err != nil {
		return false, err
	}
	if !st.Exists || !st.Running || st.Kind != want {
		return false, nil
	}
	snap, err := readSwitchSnapshot(ctx, host)
	if err != nil {
		return false, err
	}
	// A pending repair is not finished: the Server may revert to current
	// when Caddy restarts.
	if snap.fence || snap.repair != "" {
		return false, nil
	}
	if len(snap.routes) != len(expected) {
		return false, nil
	}
	byName := map[string]Route{}
	for _, rt := range snap.routes {
		byName[rt.Service] = rt
	}
	filled := make([]RouteSpec, len(expected))
	for i, sp := range expected {
		got, ok := byName[sp.Name]
		if !ok {
			return false, nil
		}
		if len(sp.Targets) == 0 {
			sp.Targets = splitTargetList(got.Target)
		}
		filled[i] = sp
	}
	return routesMatch(filled, snap.routes) == nil, nil
}

// SourceSpecs reads the Proxy's own state on host. An unreadable state is an error.
func SourceSpecs(ctx context.Context, host remote.Host) ([]RouteSpec, error) {
	snap, err := readSwitchSnapshot(ctx, host)
	if err != nil {
		return nil, err
	}
	return append([]RouteSpec(nil), snap.specs...), nil
}

func routesMatch(specs []RouteSpec, live []Route) error {
	want := map[string]Route{}
	for _, sp := range specs {
		want[sp.Name] = NormalizeRoute(RouteFromSpec(sp, effectiveTLS(specs)[sp.Name]))
	}
	for _, rt := range live {
		rt = NormalizeRoute(rt)
		got, ok := want[rt.Service]
		if !ok || rt.TLS != got.TLS || strings.Join(rt.Hosts, ",") != strings.Join(got.Hosts, ",") || strings.Join(rt.PathPrefixes, ",") != strings.Join(got.PathPrefixes, ",") || !sameSet(splitTargetList(rt.Target), splitTargetList(got.Target)) {
			return fmt.Errorf("route %s does not match", rt.Service)
		}
		delete(want, rt.Service)
	}
	for name := range want {
		return fmt.Errorf("route %s missing", name)
	}
	return nil
}

func fenceField(body, key string) string {
	for _, line := range strings.Split(body, "\n") {
		k, v, ok := strings.Cut(line, "=")
		if ok && k == key {
			return v
		}
	}
	return ""
}

func splitTargetList(target string) []string {
	if strings.TrimSpace(target) == "" {
		return nil
	}
	var out []string
	for _, t := range strings.Split(target, ",") {
		if t = strings.TrimSpace(t); t != "" {
			out = append(out, t)
		}
	}
	return out
}

func jsonMarshal(st caddyState) ([]byte, error) {
	b, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(b, '\n'), nil
}
