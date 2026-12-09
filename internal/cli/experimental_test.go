package cli

import (
	"bytes"
	"strings"
	"testing"

	"github.com/yoho-build/yoho/internal/config"
	"github.com/yoho-build/yoho/internal/ui"
)

// TestCaddyKindWarnsExperimental: an App whose Proxy is Caddy prints the
// experimental warning through internal/ui; kamal-proxy prints nothing.
func TestCaddyKindWarnsExperimental(t *testing.T) {
	for _, kind := range []string{"caddy", "kamal-proxy", ""} {
		var out bytes.Buffer
		a := &app{cfg: &config.Config{App: "a", Proxy: config.ProxyConfig{Kind: kind}}, dest: config.Destination{Servers: []string{"s"}}, ui: ui.New(&out, ui.Human, false)}
		a.warnExperimentalProxy()
		if got := strings.Contains(out.String(), "experimental"); got != (kind == "caddy") {
			t.Fatalf("kind %q: warning=%v: %q", kind, got, out.String())
		}
	}
}

// TestProxySwitchIsMarkedExperimental: the help text says so.
func TestProxySwitchIsMarkedExperimental(t *testing.T) {
	c := proxySwitchCmd(&globals{})
	if !strings.Contains(c.Short, "experimental") || !strings.HasPrefix(c.Long, "Experimental") {
		t.Fatalf("short %q long %q", c.Short, c.Long)
	}
}
