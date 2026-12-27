package deploy

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/yoho-build/yoho/internal/remote"
	"github.com/yoho-build/yoho/internal/safepath"
)

type lockFailureHost struct {
	remote.Host
	inject string
}

func (h lockFailureHost) Output(ctx context.Context, cmd remote.Cmd) (string, error) {
	cmd.Script = h.inject + "\n" + cmd.Script
	return h.Host.Output(ctx, cmd)
}

func TestLockFilesystemFailureAllowsRetry(t *testing.T) {
	for _, failure := range []string{"record", "stage", "publish", "gate", "gate-record", "canonical", "coordination"} {
		t.Run(failure, func(t *testing.T) {
			withRoot(t)
			ctx := context.Background()
			local := &remote.Local{}
			dir := LockDir("shop", "production")
			inject := "cat() { printf partial; return 1; }"
			switch failure {
			case "stage":
				inject = "mktemp() { echo 'No space left on device' >&2; return 1; }"
			case "publish":
				inject = "mv() { echo 'No space left on device' >&2; return 1; }"
			case "gate":
				inject = "mkdir() { if [ \"$1\" = " + remote.Quote(safepath.GateDir("shop", "production")) + " ]; then echo 'No space left on device' >&2; return 1; fi; command mkdir \"$@\"; }"
			case "gate-record":
				inject = "printf() { if [ \"$1\" = %s ]; then echo 'No space left on device' >&2; return 1; fi; command printf \"$@\"; }"
			case "canonical", "coordination":
				target := safepath.MetaDir("shop", "production")
				if failure == "canonical" {
					target = strings.TrimSuffix(dir, "/lock")
				}
				inject = "mkdir() { if [ \"${2:-}\" = " + remote.Quote(target) + " ]; then echo 'No space left on device' >&2; return 1; fi; command mkdir \"$@\"; }"
			}

			_, err := AcquireLock(ctx, lockFailureHost{Host: local, inject: inject}, "shop", "production", LockInfo{})
			var locked *LockedError
			if err == nil || errors.As(err, &locked) {
				t.Fatalf("filesystem failure reported as held/success: %v", err)
			}
			if !strings.Contains(err.Error(), "free disk space") && !strings.Contains(err.Error(), "No space left on device") {
				t.Fatalf("missing hint: %v", err)
			}
			if _, err := os.Stat(dir); !os.IsNotExist(err) {
				t.Fatalf("failed lock left behind: %v", err)
			}
			holder := LockInfo{
				Performer: "alice@laptop", Command: "deploy", Version: "v1", Message: "after disk recovery",
				Time: time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC), PID: 123, Boot: "boot-id",
			}
			lock, err := AcquireLock(ctx, local, "shop", "production", holder)
			if err != nil {
				t.Fatalf("retry: %v", err)
			}
			_, err = AcquireLock(ctx, local, "shop", "production", LockInfo{Performer: "bob"})
			if !errors.As(err, &locked) || locked.Holder != holder {
				t.Fatalf("contention lost holder metadata: %v (%+v)", err, locked)
			}
			st, err := ReadLock(ctx, local, "shop", "production")
			if err != nil || !st.Held || st.Info != holder {
				t.Fatalf("holder reread: %+v, err=%v", st, err)
			}
			if err := lock.Unlock(ctx); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestLockCleanupSucceedsWhenDiskFull(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name   string
		inject func(app, dest string) string
	}{
		{
			// tmpfs at 100% data usage: mkdir gate succeeds, writing gate/info.json hits ENOSPC.
			name: "tmpfs-gate-info-enospc",
			inject: func(app, dest string) string {
				return `printf() { if [ "$1" = %s ]; then echo 'printf: write error: No space left on device' >&2; return 1; fi; command printf "$@"; }`
			},
		},
		{
			// Block filesystem at 0 free blocks: mkdir gate hits ENOSPC, flock fallback serializes on MetaDir.
			name: "blockfs-gate-mkdir-enospc",
			inject: func(app, dest string) string {
				gate := remote.Quote(safepath.GateDir(app, dest))
				return "flock() { return 0; }\nmkdir() { if [ \"$1\" = " + gate + " ]; then echo 'mkdir: cannot create directory: No space left on device' >&2; return 1; fi; command mkdir \"$@\"; }"
			},
		},
		{
			// Parent directory block full: mv lock -> lock.old-$$ hits ENOSPC, retires via rm -rf.
			name: "retire-mv-enospc",
			inject: func(app, dest string) string {
				return `mv() { echo 'mv: cannot move: No space left on device' >&2; return 1; }`
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			withRoot(t)
			local := &remote.Local{}
			fullDisk := lockFailureHost{Host: local, inject: tc.inject("shop", "production")}

			// Acquire with TTL, pin committing, then verify ReadLock, UnpinCommit, and Unlock all succeed on a full disk.
			lock, err := AcquireLock(ctx, local, "shop", "production", LockInfo{Performer: "ci", Command: "deploy", TTLSeconds: 600})
			if err != nil {
				t.Fatal(err)
			}
			if err := lock.PinCommit(ctx); err != nil {
				t.Fatal(err)
			}
			st, err := ReadLock(ctx, fullDisk, "shop", "production")
			if err != nil || !st.Held || !st.Committing {
				t.Fatalf("ReadLock on full disk: %+v, err=%v", st, err)
			}
			// Rebind the lock's unpin/unlock host via direct helpers against fullDisk.
			if err := unpinCommitOne(ctx, fullDisk, "shop", "production", LockDir("shop", "production"), lock.Token); err != nil {
				t.Fatalf("unpinCommitOne on full disk: %v", err)
			}
			if err := unlockOne(ctx, fullDisk, "shop", "production", LockDir("shop", "production"), lock.Token, true); err != nil {
				t.Fatalf("unlockOne on full disk: %v", err)
			}
			if _, err := os.Stat(LockDir("shop", "production")); !os.IsNotExist(err) {
				t.Fatalf("lock remained after full-disk unlock: %v", err)
			}
			if _, err := os.Stat(safepath.GateDir("shop", "production")); !os.IsNotExist(err) {
				t.Fatalf("gate remained after full-disk unlock: %v", err)
			}

			// ReleaseLock --force must also succeed on a full disk, while still refusing a genuinely held gate.
			if _, err := AcquireLock(ctx, local, "shop", "production", LockInfo{Performer: "ci", Command: "deploy"}); err != nil {
				t.Fatal(err)
			}
			oldTries := safepath.GateTries
			safepath.GateTries = 1
			t.Cleanup(func() { safepath.GateTries = oldTries })
			gate := safepath.GateDir("shop", "production")
			if err := os.MkdirAll(gate, 0700); err != nil {
				t.Fatal(err)
			}
			var le *LockedError
			if _, _, err := ReleaseLock(ctx, fullDisk, "shop", "production", true); !errors.As(err, &le) || !le.Gate() {
				t.Fatalf("ReleaseLock must still refuse held gate on full disk: %v", err)
			}
			if err := os.RemoveAll(gate); err != nil {
				t.Fatal(err)
			}
			if _, held, err := ReleaseLock(ctx, fullDisk, "shop", "production", true); err != nil || !held {
				t.Fatalf("ReleaseLock --force on full disk: held=%t err=%v", held, err)
			}
			if _, err := os.Stat(LockDir("shop", "production")); !os.IsNotExist(err) {
				t.Fatalf("lock remained after full-disk force release: %v", err)
			}
		})
	}

	// Non-ENOSPC filesystem errors on mkdir gate must still fail (never fall back to flock).
	t.Run("non-enospc-still-fails", func(t *testing.T) {
		withRoot(t)
		local := &remote.Local{}
		lock, err := AcquireLock(ctx, local, "shop", "production", LockInfo{Performer: "ci", Command: "deploy"})
		if err != nil {
			t.Fatal(err)
		}
		gate := remote.Quote(safepath.GateDir("shop", "production"))
		denied := lockFailureHost{
			Host:   local,
			inject: "flock() { return 0; }\nmkdir() { if [ \"$1\" = " + gate + " ]; then echo 'mkdir: cannot create directory: Permission denied' >&2; return 1; fi; command mkdir \"$@\"; }",
		}
		if err := unlockOne(ctx, denied, "shop", "production", LockDir("shop", "production"), lock.Token, true); err == nil {
			t.Fatal("expected Permission denied on gate mkdir to fail")
		}
		if err := lock.Unlock(ctx); err != nil {
			t.Fatal(err)
		}
	})
}
