package cli

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/yoho-build/yoho/internal/config"
	"github.com/yoho-build/yoho/internal/deploy"
	"github.com/yoho-build/yoho/internal/hooks"
	"github.com/yoho-build/yoho/internal/release"
	"github.com/yoho-build/yoho/internal/remote"
)

func TestLockTTLScopeMatrix(t *testing.T) {
	dir := t.TempDir()
	base := func() *app {
		return &app{
			dir:      dir,
			destName: "production",
			cfg: &config.Config{
				App:     "shop",
				LockTTL: "10m",
				Servers: map[string]config.Server{"s1": {SSH: "u@h"}},
				Destinations: map[string]config.Destination{
					"production": {Servers: []string{"s1"}},
				},
			},
			dest: config.Destination{Servers: []string{"s1"}},
		}
	}

	// Normal Compose deploy gets 600s.
	a := base()
	if got := a.lockTTL(deploy.LockInfo{Command: "deploy"}); got != 600 {
		t.Fatalf("deploy TTL = %d, want 600", got)
	}
	if got := a.lockTTL(deploy.LockInfo{Command: "rollback"}); got != 600 {
		t.Fatalf("rollback TTL = %d, want 600", got)
	}
	if got := a.lockTTL(deploy.LockInfo{Command: "service move --cleanup-source"}); got != 600 {
		t.Fatalf("service move --cleanup-source TTL = %d, want 600", got)
	}

	// Exempt commands (including real backupLock command names "backup", "restore", "backup check", "backup drill") always get 0.
	for _, cmd := range []string{
		deploy.ManualLockCommand, "backup", "restore", "backup run", "backup restore", "backup check", "backup drill", "backup list",
		"app start", "db promote", "service move", "tunnel route", "deploy --cutover", "rollback --cutover",
		"remove", "preview down", "preview prune",
	} {
		if got := a.lockTTL(deploy.LockInfo{Command: cmd}); got != 0 {
			t.Fatalf("exempt command %q got TTL %d, want 0", cmd, got)
		}
	}

	// Real backupLock call sites emit non-expiring leases on disk.
	oldRoot := release.Root
	release.Root = t.TempDir()
	t.Cleanup(func() { release.Root = oldRoot })
	lh := &remote.Local{}
	for _, cmd := range []string{"backup", "restore", "backup drill"} {
		bApp := base()
		unlock, err := bApp.backupLock(lh, cmd)(context.Background())
		if err != nil {
			t.Fatalf("backupLock(%q): %v", cmd, err)
		}
		st, err := deploy.ReadLock(context.Background(), lh, "shop", "production")
		if err != nil || !st.Held || st.ExpiresAtUnix != 0 {
			t.Fatalf("backupLock(%q) must emit non-expiring lease, got %+v %v", cmd, st, err)
		}
		_ = unlock(context.Background())
	}

	// Swarm, cutover, registry, pussh, remote builder all exempt.
	a = base()
	a.dest.Runtime = "swarm"
	if got := a.lockTTL(deploy.LockInfo{Command: "deploy"}); got != 0 {
		t.Fatalf("swarm deploy got %d, want 0", got)
	}
	a = base()
	a.dest.Migrate = &config.Migrate{From: "coolify"}
	if got := a.lockTTL(deploy.LockInfo{Command: "deploy"}); got != 0 {
		t.Fatalf("migrate deploy got %d, want 0", got)
	}
	a = base()
	a.cfg.Registry = &config.Registry{Server: "ghcr.io"}
	if got := a.lockTTL(deploy.LockInfo{Command: "deploy"}); got != 0 {
		t.Fatalf("registry deploy got %d, want 0", got)
	}
	a = base()
	a.cfg.Transport.Mode = "pussh"
	if got := a.lockTTL(deploy.LockInfo{Command: "deploy"}); got != 0 {
		t.Fatalf("pussh deploy got %d, want 0", got)
	}
	a = base()
	a.cfg.Builder.Location = "remote"
	if got := a.lockTTL(deploy.LockInfo{Command: "deploy"}); got != 0 {
		t.Fatalf("remote builder deploy got %d, want 0", got)
	}
	a = base()
	a.cfg.Builder.Location = "server"
	if got := a.lockTTL(deploy.LockInfo{Command: "deploy"}); got != 0 {
		t.Fatalf("server builder deploy got %d, want 0", got)
	}
	a = base()
	a.cfg.Network.Mesh = "wireguard"
	if got := a.lockTTL(deploy.LockInfo{Command: "deploy"}); got != 0 {
		t.Fatalf("single-server wireguard mesh deploy got %d, want 0", got)
	}
	a.dest.Roles = map[string]config.Role{"app": {Services: []string{"web"}, Servers: []string{"s1"}}}
	if got := a.lockTTL(deploy.LockInfo{Command: "deploy"}); got != 0 {
		t.Fatalf("wireguard mesh roles deploy got %d, want 0", got)
	}

	// Preview destination inherits template lock_ttl override even though its
	// generated name is absent from cfg.Destinations.
	a = base()
	a.destName = "preview-pr-42"
	a.dest = config.PreviewDestination(config.Destination{Servers: []string{"s1"}, LockTTL: "20m"})
	if got := a.lockTTL(deploy.LockInfo{Command: "deploy"}); got != 1200 {
		t.Fatalf("preview inherited TTL = %d, want 1200", got)
	}
	a.dest = config.PreviewDestination(config.Destination{Servers: []string{"s1"}, LockTTL: "0"})
	if got := a.lockTTL(deploy.LockInfo{Command: "deploy"}); got != 0 {
		t.Fatalf("preview inherited 0 TTL = %d, want 0", got)
	}

	// Active locked Hook script exempts hook-running commands.
	a = base()
	hookDir := filepath.Join(dir, hooks.DefaultDir)
	if err := os.MkdirAll(hookDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(hookDir, "pre-build"), []byte("#!/bin/sh\n"), 0700); err != nil {
		t.Fatal(err)
	}
	if got := a.lockTTL(deploy.LockInfo{Command: "deploy"}); got != 0 {
		t.Fatalf("deploy with locked hook got %d, want 0", got)
	}
	// Non-hook command like app stop still uses lock_ttl.
	if got := a.lockTTL(deploy.LockInfo{Command: "app stop"}); got != 600 {
		t.Fatalf("app stop with pre-build hook got %d, want 600", got)
	}
}

func TestLockWaitAutoTakeoverAndInterruptedFailFast(t *testing.T) {
	a, out, h := lockApp(t, 3*time.Second)
	ctx := context.Background()

	// Create a lock with short expiry (2 seconds in future), let --lock-wait wait and take over.
	held, err := deploy.AcquireLock(ctx, h, "shop", "production", deploy.LockInfo{
		Performer: "dead-ci", Command: "deploy", Version: "v1", TTLSeconds: 600,
	})
	if err != nil {
		t.Fatal(err)
	}
	// Rewrite lease to expire in 1 second.
	exp := time.Now().Unix() + 1
	leasePath := filepath.Join(deploy.LockDir("shop", "production"), "lease")
	if err := os.WriteFile(leasePath, []byte(fmt.Sprintf("%s\n%d\nop1\n0\n", held.Token, exp)), 0600); err != nil {
		t.Fatal(err)
	}

	lock, err := a.acquireLock(ctx, h, deploy.LockInfo{Command: "deploy", Version: "v2"})
	if err != nil {
		t.Fatalf("wait auto-takeover failed: %v", err)
	}
	defer lock.Unlock(ctx)
	s := out.String()
	if !strings.Contains(s, `"event":"lock_expired_cleared"`) || !strings.Contains(s, `"performer":"dead-ci"`) {
		t.Fatalf("missing takeover event:\n%s", s)
	}

	// Interrupted writer must cause --lock-wait to fail fast (no waiting until deadline).
	if err := os.WriteFile(leasePath, []byte(fmt.Sprintf("%s\n%d\nop2\n0\n", lock.Token, time.Now().Unix()-5)), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(deploy.LockDir("shop", "production"), "writers", "999999"), []byte("999999\n0\n\n\n"), 0600); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	_, err = a.acquireLock(ctx, h, deploy.LockInfo{Command: "deploy", Version: "v3"})
	if err == nil || time.Since(start) > time.Second {
		t.Fatalf("expected immediate fail-fast on InterruptedWriter, err=%v elapsed=%s", err, time.Since(start))
	}
	if !strings.Contains(lockHint(err.(*deploy.LockedError)), "yoho lock release --force") {
		t.Fatalf("missing force hint: %v", err)
	}
}

func TestLockLostExitCodeFollowsStartedState(t *testing.T) {
	err := &deploy.LockLostError{Server: "s1", Reason: "expired", TTLSeconds: 600}
	if code := mutationCode(err, false); code != 11 {
		t.Fatalf("pre-mutation LockLostError exit = %d, want 11", code)
	}
	if code := mutationCode(err, true); code != 1 {
		t.Fatalf("post-mutation LockLostError exit = %d, want 1", code)
	}
}

func TestStatusDisplayWithExpiryMetadata(t *testing.T) {
	old := release.Root
	release.Root = t.TempDir()
	t.Cleanup(func() { release.Root = old })
	h := &remote.Local{}
	ctx := context.Background()
	l, err := deploy.AcquireLock(ctx, h, "shop", "production", deploy.LockInfo{
		Performer: "gitlab-runner", Command: "deploy", Version: "v1.13.1", TTLSeconds: 600,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer l.Unlock(ctx)
	st, err := deploy.ReadLock(ctx, h, "shop", "production")
	if err != nil {
		t.Fatal(err)
	}
	line := describeHolderWithMeta(st.Info, st.ServerNow, st.ExpiresAtUnix, st.ActiveWriter, st.InterruptedWriter, st.Committing, true)
	if !strings.Contains(line, "expires in") {
		t.Fatalf("expected 'expires in' in status line: %s", line)
	}
	expiredLine := describeHolderWithMeta(st.Info, st.ExpiresAtUnix+30, st.ExpiresAtUnix, false, false, false, true)
	if !strings.Contains(expiredLine, "expired 30s ago; next command will take over automatically") {
		t.Fatalf("unexpected expired status line: %s", expiredLine)
	}
}
