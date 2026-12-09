package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/yoho-build/yoho/internal/proxy"
	"github.com/yoho-build/yoho/internal/release"
	"github.com/yoho-build/yoho/internal/remote"
)

func TestClassifySwitchRetry(t *testing.T) {
	skip, source, err := classifySwitch("caddy", proxy.KindCaddy, true, "")
	if err != nil || !skip || source != "" {
		t.Fatalf("already switched %v %v %v", skip, source, err)
	}
	skip, source, err = classifySwitch("caddy", proxy.KindKamal, true, source)
	if err != nil || skip || source != proxy.KindKamal {
		t.Fatalf("remaining worker %v %v %v", skip, source, err)
	}
	if _, _, err = classifySwitch("caddy", proxy.Kind("other"), true, source); err == nil {
		t.Fatal("foreign kind was accepted")
	}
	if _, _, err = classifySwitch("caddy", proxy.KindKamal, false, source); err == nil {
		t.Fatal("absent server was accepted")
	}
}

func TestSwitchDryRunRejectsAbort(t *testing.T) {
	if !conflictingSwitchFlags(true, true, false) || !conflictingSwitchFlags(true, false, true) || !conflictingSwitchFlags(false, true, true) {
		t.Fatal("dry-run, abort and resume must be mutually exclusive")
	}
	if conflictingSwitchFlags(true, false, false) {
		t.Fatal("dry-run alone was rejected")
	}
}

func TestPreflightChangesNoServer(t *testing.T) {
	changed, err := preflightThenSwitch([]string{"a", "b"}, func(h string) error {
		if h == "b" {
			return fmt.Errorf("no proxy")
		}
		return nil
	}, func(string) error {
		t.Fatal("ran a switch during preflight")
		return nil
	})
	if err == nil || len(changed) != 0 || !strings.Contains(err.Error(), "switched: none") {
		t.Fatalf("%v %v", err, changed)
	}
}

func TestRecoveryVisitsEveryServer(t *testing.T) {
	var seen []string
	changed, idle, err := visitRecovery([]string{"a", "b"}, func(h string) error {
		seen = append(seen, h)
		if h == "a" {
			return proxy.ErrNoSwitchFence
		}
		return nil
	})
	if err != nil || len(idle) != 1 || idle[0] != "a" || len(changed) != 1 || changed[0] != "b" || len(seen) != 2 {
		t.Fatalf("%v %v %v %v", err, idle, changed, seen)
	}
}

type uncachedHost struct{}

func (uncachedHost) Name() string { return "s" }
func (uncachedHost) Close() error { return nil }
func (uncachedHost) ReadFile(context.Context, string, bool) ([]byte, error) {
	return nil, fmt.Errorf("read: %w", os.ErrNotExist)
}
func (uncachedHost) WriteFile(context.Context, string, []byte, os.FileMode, bool) error { return nil }
func (uncachedHost) Output(_ context.Context, c remote.Cmd) (string, error) {
	switch {
	case strings.Contains(c.Script, "docker version"):
		return "24.0.0", nil
	case strings.Contains(c.Script, "command -v flock"):
		return "ok", nil
	case strings.Contains(c.Script, "kamal-proxy.state"):
		return "kind=kamal-proxy\nkamal ABSENT\n.\n", nil
	case strings.Contains(c.Script, "kamal-proxy list"):
		return "kind=kamal-proxy\n{}\n", nil
	case strings.Contains(c.Script, "yoho.proxy.config"):
		return "|true|img|", nil
	case strings.Contains(c.Script, "digest="):
		// The shared-lock snapshot read: a running kamal-proxy.
		return "status=true\nkind=kamal-proxy\ngen=-1\n\ndigest=" + strings.Repeat("0", 64), nil
	default:
		return "", nil
	}
}
func (uncachedHost) Run(_ context.Context, c remote.Cmd) error {
	if strings.Contains(c.Script, "image inspect") {
		return errors.New("missing image")
	}
	return nil
}

func TestDryRunUncachedImageDoesNotPanic(t *testing.T) {
	g := previewFixture(t, "")
	cfg := g.configPath
	old := release.Root
	release.Root = t.TempDir()
	t.Cleanup(func() { release.Root = old })
	previous := connectServer
	connectServer = func(string, string, bool, remote.SSHOptions) (remote.Host, error) { return uncachedHost{}, nil }
	t.Cleanup(func() { connectServer = previous })
	root := newRoot(g)
	root.SetOut(os.Stdout)
	root.SetErr(os.Stdout)
	root.SetArgs([]string{"--config", cfg, "proxy", "switch", "--kind", "caddy", "--dry-run", "--yes", "-d", "staging"})
	defer func() {
		if recover() != nil {
			t.Fatal("dry-run panicked")
		}
	}()
	if err := root.ExecuteContext(context.Background()); err != nil {
		t.Fatal(err)
	}
}
