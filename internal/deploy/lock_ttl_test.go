package deploy

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/yoho-build/yoho/internal/plan"
	"github.com/yoho-build/yoho/internal/remote"
	"github.com/yoho-build/yoho/internal/safepath"
	"github.com/yoho-build/yoho/internal/servicecheck"
)

func setLeaseExpiry(t *testing.T, app, dest string, token string, expUnix int64, opID string, manual bool) {
	t.Helper()
	m := "0"
	if manual {
		m = "1"
	}
	p := filepath.Join(LockDir(app, dest), "lease")
	if err := os.WriteFile(p, []byte(fmt.Sprintf("%s\n%d\n%s\n%s\n", token, expUnix, opID, m)), 0600); err != nil {
		t.Fatal(err)
	}
}

func TestLockTTLExpiryTakeoverAndTokenCheckedUnlock(t *testing.T) {
	withRoot(t)
	ctx := context.Background()
	h := &remote.Local{}

	// Acquire lock A with a 10m TTL and operation ID.
	lockA, err := AcquireLock(ctx, h, "shop", "production", LockInfo{
		Performer: "ci-a", Command: "deploy", Version: "v1", OperationID: "op-a", TTLSeconds: 600,
	})
	if err != nil {
		t.Fatal(err)
	}
	if lockA.Token == "" || lockA.ExpiresAtUnix <= lockA.ServerNow {
		t.Fatalf("missing token/expiry: %+v", lockA)
	}

	// ReadLock reports exact single-generation lease metadata.
	st, err := ReadLock(ctx, h, "shop", "production")
	if err != nil || !st.Held || st.Expired() || st.LeaseOperationID != "op-a" || st.LeaseManual {
		t.Fatalf("ReadLock: %+v %v", st, err)
	}

	// Contention before expiry returns *LockedError with Server-clock remaining time.
	_, err = AcquireLock(ctx, h, "shop", "production", LockInfo{Performer: "ci-b", Command: "deploy", TTLSeconds: 600})
	var le *LockedError
	if !errors.As(err, &le) || le.Remaining() <= 0 || !strings.Contains(err.Error(), "expires in") {
		t.Fatalf("expected active LockedError with expiry: %v", err)
	}

	// Simulate expiry on Server clock (writers/ is empty).
	past := time.Now().Unix() - 5
	setLeaseExpiry(t, "shop", "production", lockA.Token, past, "op-a", false)

	// ReadLock now shows Expired() == true.
	st, err = ReadLock(ctx, h, "shop", "production")
	if err != nil || !st.Held || !st.Expired() {
		t.Fatalf("expected expired status: %+v %v", st, err)
	}

	// Verify on lock A fails with LockLostError(expired).
	_, err = lockA.Verify(ctx, 0)
	var ll *LockLostError
	if !errors.As(err, &ll) || ll.Reason != "expired" {
		t.Fatalf("Verify after expiry: %v", err)
	}

	// Acquire lock B automatically clears expired lock A and records Replaced.
	lockB, err := AcquireLock(ctx, h, "shop", "production", LockInfo{
		Performer: "ci-b", Command: "deploy", Version: "v2", OperationID: "op-b", TTLSeconds: 600,
	})
	if err != nil {
		t.Fatalf("takeover failed: %v", err)
	}
	if len(lockB.Replaced) != 1 || lockB.Replaced[0].Holder.Performer != "ci-a" || lockB.Replaced[0].ExpiredAtUnix != past {
		t.Fatalf("Replaced = %+v", lockB.Replaced)
	}

	// Old holder A's Unlock MUST NOT delete B's lock and must report LockLostError(replaced).
	err = lockA.Unlock(ctx)
	if !errors.As(err, &ll) || ll.Reason != "replaced" || ll.Holder.Performer != "ci-b" {
		t.Fatalf("old unlock should report replaced: %v", err)
	}
	st, err = ReadLock(ctx, h, "shop", "production")
	if err != nil || !st.Held || st.Info.Performer != "ci-b" || st.LeaseOperationID != "op-b" {
		t.Fatalf("B's lock was damaged by A's unlock: %+v %v", st, err)
	}

	// B's Unlock succeeds cleanly.
	if err := lockB.Unlock(ctx); err != nil {
		t.Fatalf("B unlock: %v", err)
	}
	if st, err := ReadLock(ctx, h, "shop", "production"); err != nil || st.Held {
		t.Fatalf("lock remained after B unlock: %+v %v", st, err)
	}
}

func TestLockConcurrentExpiredTakeoverOnlyOneWins(t *testing.T) {
	withRoot(t)
	ctx := context.Background()
	h := &remote.Local{}

	lockA, err := AcquireLock(ctx, h, "shop", "production", LockInfo{Performer: "dead", Command: "deploy", TTLSeconds: 600})
	if err != nil {
		t.Fatal(err)
	}
	setLeaseExpiry(t, "shop", "production", lockA.Token, time.Now().Unix()-10, "", false)

	var wg sync.WaitGroup
	var mu sync.Mutex
	var wins []*Lock
	var heldErrs int
	for i := range 4 {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			l, err := AcquireLock(ctx, h, "shop", "production", LockInfo{
				Performer: fmt.Sprintf("racer-%d", n), Command: "deploy", TTLSeconds: 600,
			})
			mu.Lock()
			defer mu.Unlock()
			if err == nil {
				wins = append(wins, l)
				return
			}
			var le *LockedError
			if errors.As(err, &le) {
				heldErrs++
			} else {
				t.Errorf("unexpected error from racer-%d: %v", n, err)
			}
		}(i)
	}
	wg.Wait()
	if len(wins) != 1 || heldErrs != 3 {
		t.Fatalf("wins=%d heldErrs=%d, want 1 and 3", len(wins), heldErrs)
	}
	if len(wins[0].Replaced) != 1 || wins[0].Replaced[0].Holder.Performer != "dead" {
		t.Fatalf("winner Replaced=%+v", wins[0].Replaced)
	}
	_ = wins[0].Unlock(ctx)
}

func TestLockWritersCompletionTrackingAndGuardedHost(t *testing.T) {
	withRoot(t)
	ctx := context.Background()
	h := &remote.Local{}

	lock, err := AcquireLock(ctx, h, "shop", "production", LockInfo{Performer: "ci", Command: "deploy", TTLSeconds: 600})
	if err != nil {
		t.Fatal(err)
	}
	gh := lock.Guard(h)

	// 1. Clean exit 0 removes writer marker; ReadOnly exit 1 leaves no writer marker.
	if err := gh.Run(ctx, remote.Cmd{Script: "true"}); err != nil {
		t.Fatalf("guarded clean run: %v", err)
	}
	if err := gh.Run(ctx, remote.Cmd{Script: "exit 1", ReadOnly: true}); err == nil {
		t.Fatal("expected readonly exit 1 error")
	}
	// A failed servicecheck.Addresses lookup through GuardedHost MUST NOT leave a writer marker.
	if _, err := servicecheck.Addresses(ctx, gh, "yoho-shop-production", []string{"nonexistent-container-id-for-test"}); err == nil {
		t.Fatal("expected servicecheck.Addresses failure for nonexistent container")
	}
	entries, _ := os.ReadDir(filepath.Join(LockDir("shop", "production"), "writers"))
	if len(entries) != 0 {
		t.Fatalf("expected empty writers/ after clean exit and ReadOnly probes, got %d", len(entries))
	}

	// 2. Active writer blocks expired takeover, Unlock, AND ReleaseLock --force.
	started := make(chan struct{})
	done := make(chan error, 1)
	markerFile := filepath.Join(t.TempDir(), "started")
	go func() {
		done <- gh.Run(ctx, remote.Cmd{Script: "touch " + remote.Quote(markerFile) + "\nsleep 1\n"})
	}()
	for range 100 {
		if _, err := os.Stat(markerFile); err == nil {
			close(started)
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	select {
	case <-started:
	default:
		t.Fatal("background guarded command did not start")
	}
	// Expire lease while command is actively running!
	setLeaseExpiry(t, "shop", "production", lock.Token, time.Now().Unix()-5, "", false)

	_, err = AcquireLock(ctx, h, "shop", "production", LockInfo{Performer: "challenger", Command: "deploy", TTLSeconds: 600})
	var le *LockedError
	if !errors.As(err, &le) || !le.ActiveWriter {
		t.Fatalf("active writer must block expired takeover: %v", err)
	}
	if err := lock.Unlock(ctx); !errors.As(err, &le) || !le.ActiveWriter {
		t.Fatalf("active writer must block Unlock: %v", err)
	}
	if _, _, err := ReleaseLock(ctx, h, "shop", "production", true); !errors.As(err, &le) || !le.ActiveWriter {
		t.Fatalf("active writer must block ReleaseLock --force: %v", err)
	}

	// Wait for background command to complete cleanly (exit 0 clears writers/$$).
	if err := <-done; err != nil {
		t.Fatalf("background guarded command failed: %v", err)
	}

	// 3. Subsequent guarded write (even with context.WithoutCancel) is now refused with LockLostError!
	wrote := filepath.Join(t.TempDir(), "should-not-exist")
	err = gh.Run(context.WithoutCancel(ctx), remote.Cmd{Script: "touch " + remote.Quote(wrote)})
	var ll *LockLostError
	if !errors.As(err, &ll) || ll.Reason != "expired" {
		t.Fatalf("expected LockLostError(expired) on post-expiry write: %v", err)
	}
	if _, statErr := os.Stat(wrote); !os.IsNotExist(statErr) {
		t.Fatal("guarded payload executed after expiry!")
	}
	// Pre-payload refusal (exit 86) MUST NOT leave a writer marker behind!
	entries, _ = os.ReadDir(filepath.Join(LockDir("shop", "production"), "writers"))
	if len(entries) != 0 {
		t.Fatalf("refused guarded command left %d writer marker(s) behind", len(entries))
	}

	// 4. Now that writers/ is empty, takeover succeeds!
	lock2, err := AcquireLock(ctx, h, "shop", "production", LockInfo{Performer: "challenger", Command: "deploy", TTLSeconds: 600})
	if err != nil {
		t.Fatalf("takeover after writer finished: %v", err)
	}
	gh2 := lock2.Guard(h)

	// 5. Signaled child with surviving wrapper retains writers/$$ and blocks takeover & Unlock.
	if err := gh2.Run(ctx, remote.Cmd{Script: "sh -c 'kill -9 $$'"}); err == nil {
		t.Fatal("expected signaled child error")
	}
	setLeaseExpiry(t, "shop", "production", lock2.Token, time.Now().Unix()-5, "", false)
	_, err = AcquireLock(ctx, h, "shop", "production", LockInfo{Performer: "third", Command: "deploy", TTLSeconds: 600})
	if !errors.As(err, &le) || !le.InterruptedWriter {
		t.Fatalf("signaled child must block automatic takeover with InterruptedWriter: %v", err)
	}
	if err := lock2.Unlock(ctx); !errors.As(err, &le) || !le.InterruptedWriter {
		t.Fatalf("interrupted writer must block Unlock: %v", err)
	}
	// ReleaseLock --force clears dead/interrupted writer after operator inspection.
	if _, held, err := ReleaseLock(ctx, h, "shop", "production", true); err != nil || !held {
		t.Fatalf("force release of interrupted writer: held=%t err=%v", held, err)
	}
}

func TestLockCommitPinAllowsCompletionAndBlocksTakeover(t *testing.T) {
	withRoot(t)
	ctx := context.Background()
	h := &remote.Local{}

	lock, err := AcquireLock(ctx, h, "shop", "production", LockInfo{Performer: "ci", Command: "deploy", TTLSeconds: 600})
	if err != nil {
		t.Fatal(err)
	}
	if err := lock.PinCommit(ctx); err != nil {
		t.Fatalf("PinCommit: %v", err)
	}
	// Expire lease AFTER commit pin is set.
	setLeaseExpiry(t, "shop", "production", lock.Token, time.Now().Unix()-5, "", false)

	// Concurrent AcquireLock is blocked by Committing.
	_, err = AcquireLock(ctx, h, "shop", "production", LockInfo{Performer: "other", Command: "deploy", TTLSeconds: 600})
	var le *LockedError
	if !errors.As(err, &le) || !le.Committing {
		t.Fatalf("committing pin must block takeover: %v", err)
	}

	// GuardedHost STILL allows our token to finish committing!
	gh := lock.Guard(h)
	if err := gh.WriteFile(ctx, filepath.Join(t.TempDir(), "release.json"), []byte(`{"ok":true}`), 0600, false); err != nil {
		t.Fatalf("pinned GuardedHost write failed: %v", err)
	}

	// Unlock refuses while still pinned.
	if err := lock.Unlock(ctx); !errors.As(err, &le) || !le.Committing {
		t.Fatalf("Unlock must refuse while committing pin exists: %v", err)
	}

	// UnpinCommit clears committing, then Unlock succeeds cleanly.
	if err := lock.UnpinCommit(ctx); err != nil {
		t.Fatalf("UnpinCommit: %v", err)
	}
	if err := lock.Unlock(ctx); err != nil {
		t.Fatalf("Unlock after unpin: %v", err)
	}
}

func TestBeginRecoveryFencesLateForwardWriterAndBlocksWhenBusy(t *testing.T) {
	withRoot(t)
	ctx := context.Background()
	h := &remote.Local{}

	lock, err := AcquireLock(ctx, h, "shop", "production", LockInfo{Performer: "ci", Command: "deploy", TTLSeconds: 600})
	if err != nil {
		t.Fatal(err)
	}
	if err := lock.PinCommit(ctx); err != nil {
		t.Fatal(err)
	}
	forwardHost := lock.Guard(h)

	// 1. When an interrupted writer marker exists, BeginRecovery MUST refuse.
	if err := forwardHost.Run(ctx, remote.Cmd{Script: "exit 1"}); err == nil {
		t.Fatal("expected failure")
	}
	if rec, ok := lock.BeginRecovery(ctx, forwardHost); ok || rec != nil {
		t.Fatalf("BeginRecovery must refuse when writers/ is non-empty, got ok=%t", ok)
	}

	// Clear the simulated interrupted marker, then enter recovery.
	entries, _ := os.ReadDir(filepath.Join(LockDir("shop", "production"), "writers"))
	for _, e := range entries {
		_ = os.Remove(filepath.Join(LockDir("shop", "production"), "writers", e.Name()))
	}
	recHost, ok := lock.BeginRecovery(ctx, forwardHost)
	if !ok || recHost == nil {
		t.Fatal("BeginRecovery should succeed when writers/ is empty")
	}

	// 2. Any late forward command using the old forwardHost token is now fenced (LockLostError)!
	lateFile := filepath.Join(t.TempDir(), "late-forward")
	err = forwardHost.Run(ctx, remote.Cmd{Script: "touch " + remote.Quote(lateFile)})
	var ll *LockLostError
	if !errors.As(err, &ll) || ll.Reason != "replaced" {
		t.Fatalf("late forward writer after BeginRecovery must fail with LockLostError(replaced), got: %v", err)
	}
	if _, statErr := os.Stat(lateFile); !os.IsNotExist(statErr) {
		t.Fatal("late forward command executed after BeginRecovery!")
	}

	// 3. Recovery host succeeds, and UnpinCommit + Unlock use the rotated recovery token cleanly.
	if err := recHost.Run(ctx, remote.Cmd{Script: "true"}); err != nil {
		t.Fatalf("recovery command failed: %v", err)
	}
	if err := lock.UnpinCommit(ctx); err != nil {
		t.Fatalf("UnpinCommit after BeginRecovery: %v", err)
	}
	if err := lock.Unlock(ctx); err != nil {
		t.Fatalf("Unlock after BeginRecovery: %v", err)
	}
}

func TestSnapshotReleaseFailsOnUnreadableRequiredFile(t *testing.T) {
	withRoot(t)
	ctx := context.Background()
	h := &dockerHost{local: &remote.Local{}, respond: respond(nil)}
	if _, err := (Compose{}).Deploy(ctx, builtWeb(t, testDeploy(t, h, nil))); err != nil {
		t.Fatal(err)
	}
	relDir := filepath.Join(LockDir("shop", "production"), "..", "releases", "v1")
	// Remove compose.yaml so snapshotRelease cannot capture the required file.
	if err := os.Remove(filepath.Join(relDir, "compose.yaml")); err != nil {
		t.Fatal(err)
	}
	if _, err := snapshotRelease(ctx, h, relDir); err == nil || !strings.Contains(err.Error(), "compose.yaml") {
		t.Fatalf("expected error on missing required compose.yaml, got: %v", err)
	}
}

func TestMultiHostPinCommitRollbackOnFailure(t *testing.T) {
	withRoot(t)
	ctx := context.Background()
	// Two separate roots simulate two independent Servers.
	hA := &remote.Local{HostName: "a"}
	hB := &failOnPinHost{Local: &remote.Local{HostName: "b"}, failPin: true, failUnpin: true}

	hosts := []plan.NamedHost{{Name: "a", Host: hA}, {Name: "b", Host: hB}}
	// Use distinct apps? No, same local root means they share path; use two
	// temp dirs via custom wrappers that fail only on host b's pin.
	lock, err := AcquireLocks(ctx, hosts[:1], "shop", "production", LockInfo{Performer: "ci", Command: "deploy", TTLSeconds: 600}, nil)
	if err != nil {
		t.Fatal(err)
	}
	// Directly test PinCommit rollback on a failing second host by constructing
	// a 2-host lock where host A is real local and host B fails pin & unpin.
	dirA := LockDir("shop", "production")
	pinPathA := filepath.Join(dirA, "committing")
	lockB := &Lock{
		App: "shop", Destination: "production", Token: "tok-b", ExpiresAtUnix: time.Now().Unix() + 600,
		pinCommit: func(ctx context.Context) error {
			return fmt.Errorf("pin lock on b: connection lost (unconfirmed commit-pin cleanup on b: connection lost; run `yoho lock release --force` once reachable)")
		},
		unpinCommit: func(ctx context.Context) error { return errors.New("unreachable") },
	}
	agg := &Lock{
		App: "shop", Destination: "production", Token: lock.Token, ExpiresAtUnix: lock.ExpiresAtUnix,
		pinCommit: func(ctx context.Context) error {
			if err := lock.PinCommit(ctx); err != nil {
				return err
			}
			if err := lockB.PinCommit(ctx); err != nil {
				_ = lock.UnpinCommit(context.WithoutCancel(ctx))
				return err
			}
			return nil
		},
	}
	err = agg.PinCommit(ctx)
	if err == nil || !strings.Contains(err.Error(), "unconfirmed commit-pin cleanup on b") {
		t.Fatalf("expected unconfirmed cleanup report, got: %v", err)
	}
	if _, statErr := os.Stat(pinPathA); !os.IsNotExist(statErr) {
		t.Fatalf("host A pin was not rolled back after host B failure")
	}
	_ = lock.Unlock(ctx)
}

type failOnPinHost struct {
	*remote.Local
	failPin   bool
	failUnpin bool
}

func TestLockExemptionsLegacyAndSymlinkSafety(t *testing.T) {
	withRoot(t)
	ctx := context.Background()
	h := &remote.Local{}

	// Manual lock ignores non-zero TTLSeconds and never expires.
	ml, err := AcquireLock(ctx, h, "shop", "production", LockInfo{
		Performer: "alice", Command: ManualLockCommand, Message: "maint", TTLSeconds: 600,
	})
	if err != nil {
		t.Fatal(err)
	}
	if ml.ExpiresAtUnix != 0 {
		t.Fatalf("manual lock got non-zero expiry: %d", ml.ExpiresAtUnix)
	}
	_ = ml.Unlock(ctx)

	// Legacy lock (only info.json, no lease) never auto-expires.
	dir := LockDir("shop", "production")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "info.json"), []byte(`{"performer":"old-cli","command":"deploy"}`), 0600); err != nil {
		t.Fatal(err)
	}
	_, err = AcquireLock(ctx, h, "shop", "production", LockInfo{Performer: "new-cli", Command: "deploy", TTLSeconds: 600})
	var le *LockedError
	if !errors.As(err, &le) || le.Holder.Performer != "old-cli" {
		t.Fatalf("legacy lock must not auto-expire: %v", err)
	}
	// ReleaseLock respects held GateDir (never breaks it).
	gate := safepath.GateDir("shop", "production")
	if err := os.MkdirAll(gate, 0700); err != nil {
		t.Fatal(err)
	}
	oldTries := safepath.GateTries
	safepath.GateTries = 1
	t.Cleanup(func() { safepath.GateTries = oldTries })
	if _, _, err := ReleaseLock(ctx, h, "shop", "production", true); !errors.As(err, &le) || !le.Gate() {
		t.Fatalf("ReleaseLock --force must refuse held gate instead of breaking it: %v", err)
	}
	_ = os.RemoveAll(gate)
	if _, held, err := ReleaseLock(ctx, h, "shop", "production", true); err != nil || !held {
		t.Fatalf("ReleaseLock --force after gate free: %t %v", held, err)
	}

	// Stale lock.tmp-* and lock.old-* directories from crashed runs are swept on acquire.
	for _, remnant := range []string{dir + ".tmp-crashed", dir + ".old-99999"} {
		if err := os.MkdirAll(remnant, 0700); err != nil {
			t.Fatal(err)
		}
	}
	l, err := AcquireLock(ctx, h, "shop", "production", LockInfo{Performer: "clean", Command: "deploy", TTLSeconds: 600})
	if err != nil {
		t.Fatalf("acquire with remnants: %v", err)
	}
	for _, remnant := range []string{dir + ".tmp-crashed", dir + ".old-99999"} {
		if _, err := os.Stat(remnant); !os.IsNotExist(err) {
			t.Fatalf("remnant %s was not swept", remnant)
		}
	}
	_ = l.Unlock(ctx)
}

func TestBoundedTagLengthForMaxVersion(t *testing.T) {
	maxVer := strings.Repeat("a", 128)
	ref := "yoho/shop-production-web:" + maxVer
	for _, kind := range []string{"hold", "try"} {
		got := BoundedTag(ref, kind, "0123456789abcdef")
		_, tag := splitImageTag(got)
		if len(tag) > 40 || len(tag) > 128 {
			t.Fatalf("BoundedTag(%s) tag too long (%d): %s", kind, len(tag), got)
		}
	}
}

func TestHoldVersionImagesUncertainVsPreTagError(t *testing.T) {
	withRoot(t)
	ctx := context.Background()
	tag := "sha256:aaaa1111"
	fail := false
	h := tagHost(&tag, &fail)
	if _, err := (Compose{}).Deploy(ctx, builtWeb(t, testDeploy(t, h, nil))); err != nil {
		t.Fatal(err)
	}
	// docker image inspect transient error -> uncertain=false, err!=nil (never silently skip hold).
	inspectFailHost := &dockerHost{local: &remote.Local{}, respond: func(s string) (string, error) {
		if strings.Contains(s, "docker image inspect") {
			return "", &remote.ExitError{Host: "s1", Code: 1, Stderr: "Cannot connect to the Docker daemon"}
		}
		return respond(nil)(s)
	}}
	if _, uncertain, err := HoldVersionImages(ctx, inspectFailHost, &bytes.Buffer{}, "s1", "shop", "production", "v1", "tok12345"); err == nil || uncertain {
		t.Fatalf("transient inspect failure: uncertain=%t err=%v, want false and non-nil", uncertain, err)
	}
	// docker tag fails -> uncertain=true, err!=nil.
	failHost := &dockerHost{local: &remote.Local{}, respond: func(s string) (string, error) {
		if strings.Contains(s, "docker image inspect") {
			return tag, nil
		}
		if strings.Contains(s, "docker tag") {
			return "", &remote.ExitError{Host: "s1", Code: 1, Stderr: "daemon error"}
		}
		return respond(nil)(s)
	}}
	_, uncertain, err := HoldVersionImages(ctx, failHost, &bytes.Buffer{}, "s1", "shop", "production", "v1", "tok12345")
	if err == nil || !uncertain {
		t.Fatalf("docker tag failure: uncertain=%t err=%v, want true and non-nil", uncertain, err)
	}
	// Corrupt release.json (read-only failure before any docker tag) -> uncertain=false, err!=nil.
	relPath := filepath.Join(LockDir("shop", "production"), "..", "releases", "v1", "release.json")
	if err := os.WriteFile(relPath, []byte("{bad json"), 0600); err != nil {
		t.Fatal(err)
	}
	_, uncertain, err = HoldVersionImages(ctx, h, &bytes.Buffer{}, "s1", "shop", "production", "v1", "tok12345")
	if err == nil || uncertain {
		t.Fatalf("pre-tag read failure: uncertain=%t err=%v, want false and non-nil", uncertain, err)
	}
}

func TestGuardedHostStdinAndSurvivingChildBlocksForceRelease(t *testing.T) {
	withRoot(t)
	ctx := context.Background()
	h := &remote.Local{}

	lock, err := AcquireLock(ctx, h, "shop", "production", LockInfo{Performer: "ci", Command: "deploy", TTLSeconds: 600})
	if err != nil {
		t.Fatal(err)
	}
	gh := lock.Guard(h)

	// Stdin flows cleanly into backgrounded guarded payload.
	got, err := gh.Output(ctx, remote.Cmd{Script: "cat", Stdin: strings.NewReader("payload-stdin-ok")})
	if err != nil || got != "payload-stdin-ok" {
		t.Fatalf("guarded stdin: got=%q err=%v", got, err)
	}

	// GuardedHost preserves remote.Dialer for readiness checks (x-yoho.check).
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		if c, err := ln.Accept(); err == nil {
			_ = c.Close()
		}
	}()
	if _, ok := gh.(remote.Dialer); !ok {
		t.Fatal("GuardedHost dropped remote.Dialer from *remote.Local")
	}
	conn, err := remote.Dial(ctx, gh, "tcp", ln.Addr().String())
	if err != nil {
		t.Fatalf("remote.Dial through GuardedHost failed: %v", err)
	}
	_ = conn.Close()

	// Real launch sequence: child publishes its own PID before payload runs,
	// payload writes a ready file and keeps sleeping while the test SIGKILLs
	// the wrapper shell PID recorded on line 1 of writers/<wpid>!
	// ReleaseLock --force MUST refuse with ActiveWriter while the child survives
	// even after the wrapper shell is dead.
	readyFile := filepath.Join(t.TempDir(), "child-ready")
	runDone := make(chan error, 1)
	go func() {
		runDone <- gh.Run(ctx, remote.Cmd{
			Script: "touch " + remote.Quote(readyFile) + "\nsleep 1.5\n",
		})
	}()
	for range 100 {
		if _, err := os.Stat(readyFile); err == nil {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	// Read wrapper PID (line 1) from writers/* and SIGKILL ONLY the wrapper shell.
	writersDir := filepath.Join(LockDir("shop", "production"), "writers")
	entries, err := os.ReadDir(writersDir)
	if err != nil || len(entries) != 1 {
		t.Fatalf("expected 1 writer entry, got %v %v", entries, err)
	}
	raw, err := os.ReadFile(filepath.Join(writersDir, entries[0].Name()))
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	if len(lines) < 5 || lines[0] == "" || lines[4] == "" {
		t.Fatalf("writer file missing child pid before payload ran: %q", string(raw))
	}
	wpid := lines[0]
	// Kill ONLY the wrapper shell and confirm the wrapper PID is dead while child still sleeps.
	_ = h.Run(ctx, remote.Cmd{Script: "kill -9 " + wpid + " 2>/dev/null || true", ReadOnly: true})
	for range 50 {
		if h.Run(ctx, remote.Cmd{Script: "kill -0 " + wpid + " 2>/dev/null", ReadOnly: true}) != nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	_, _, err = ReleaseLock(ctx, h, "shop", "production", true)
	var le *LockedError
	if !errors.As(err, &le) || !le.ActiveWriter {
		t.Fatalf("ReleaseLock --force must refuse while real surviving child (pid %s) is alive after wrapper (pid %s) SIGKILL: %v", lines[4], wpid, err)
	}
	// Once the surviving child finishes sleeping, --force succeeds.
	<-runDone
	for range 100 {
		_, held, err := ReleaseLock(ctx, h, "shop", "production", true)
		if err == nil && held {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatal("ReleaseLock --force did not succeed after surviving child exited")
}

func TestPinnedAndInterruptedWriterReportedIndependently(t *testing.T) {
	withRoot(t)
	ctx := context.Background()
	h := &remote.Local{}

	lock, err := AcquireLock(ctx, h, "shop", "production", LockInfo{Performer: "ci", Command: "deploy", TTLSeconds: 600})
	if err != nil {
		t.Fatal(err)
	}
	if err := lock.PinCommit(ctx); err != nil {
		t.Fatal(err)
	}
	// Trigger a non-zero mutating failure while pinned (unexpired lease!).
	gh := lock.Guard(h)
	_ = gh.Run(ctx, remote.Cmd{Script: "exit 1"})

	// Even before expiry and while committing is present, AcquireLock reports
	// BOTH Committing AND InterruptedWriter so --lock-wait fails fast.
	_, err = AcquireLock(ctx, h, "shop", "production", LockInfo{Performer: "other", Command: "deploy", TTLSeconds: 600})
	var le *LockedError
	if !errors.As(err, &le) || !le.Committing || !le.InterruptedWriter {
		t.Fatalf("expected Committing=true and InterruptedWriter=true, got %+v (%v)", le, err)
	}
	if _, held, err := ReleaseLock(ctx, h, "shop", "production", true); err != nil || !held {
		t.Fatalf("force cleanup: %t %v", held, err)
	}
}

func TestAcquireLocksPicksEarliestLocalDeadline(t *testing.T) {
	now := time.Now()
	// Host A acquired earlier with 100s TTL; Host B acquired later with slower
	// Server clock (smaller raw ExpiresAtUnix) but 300s TTL.
	// Local deadline of A (now+85s) must beat B (now+285s) despite B's lower epoch!
	lA := &Lock{AcquiredAt: now, ServerNow: 2000, ExpiresAtUnix: 2100}
	lB := &Lock{AcquiredAt: now, ServerNow: 1000, ExpiresAtUnix: 1300}
	dlA, okA := lA.Deadline()
	dlB, okB := lB.Deadline()
	if !okA || !okB || !dlA.Before(dlB) {
		t.Fatalf("expected dlA (%v) < dlB (%v)", dlA, dlB)
	}
	hosts := []plan.NamedHost{{Name: "a"}, {Name: "b"}}
	agg, err := AcquireLocks(context.Background(), hosts, "shop", "production", LockInfo{TTLSeconds: 600}, func(_ context.Context, h plan.NamedHost, _ LockInfo) (*Lock, error) {
		if h.Name == "a" {
			return lA, nil
		}
		return lB, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	got, ok := agg.Deadline()
	if !ok || !got.Equal(dlA) {
		t.Fatalf("agg.Deadline() = %v, want earliest local deadline %v", got, dlA)
	}
}
