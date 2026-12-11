package operation

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/yoho-build/yoho/internal/release"
	"github.com/yoho-build/yoho/internal/remote"
)

func TestRecordRecoveryAndAtomicUpdates(t *testing.T) {
	old := release.Root
	release.Root = filepath.Join(t.TempDir(), "yoho")
	t.Cleanup(func() { release.Root = old })
	h := &remote.Local{}
	ctx := context.Background()
	r := Record{ID: "operation1", Command: "deploy", Started: time.Now().UTC(), State: "running", Services: map[string]string{}}
	if err := Save(ctx, h, "shop", "production", r); err != nil {
		t.Fatal(err)
	}
	got, err := Read(ctx, h, "shop", "production", r.ID)
	if err != nil || got.Outcome != "unknown" {
		t.Fatalf("%+v %v", got, err)
	}
	lock := filepath.Join(release.AppDir("shop", "production"), "lock")
	if err = os.Mkdir(lock, 0700); err != nil {
		t.Fatal(err)
	}
	// Bare lock without matching lease does not prove ownership of operation1.
	got, err = Read(ctx, h, "shop", "production", r.ID)
	if err != nil || got.State != "running" || got.Outcome != "unknown" || got.LockHeld {
		t.Fatalf("bare lock should not count as held for operation1: %+v %v", got, err)
	}
	// Matching unexpired non-manual lease proves ownership.
	future := time.Now().Unix() + 600
	if err = os.WriteFile(filepath.Join(lock, "lease"), []byte(fmt.Sprintf("tok1\n%d\n%s\n0\n", future, r.ID)), 0600); err != nil {
		t.Fatal(err)
	}
	got, err = Read(ctx, h, "shop", "production", r.ID)
	if err != nil || got.State != "running" || got.Outcome != "unknown" || !got.LockHeld {
		t.Fatalf("matching unexpired lease: %+v %v", got, err)
	}
	// Expired lease is not held.
	past := time.Now().Unix() - 10
	if err = os.WriteFile(filepath.Join(lock, "lease"), []byte(fmt.Sprintf("tok1\n%d\n%s\n0\n", past, r.ID)), 0600); err != nil {
		t.Fatal(err)
	}
	got, err = Read(ctx, h, "shop", "production", r.ID)
	if err != nil || got.LockHeld {
		t.Fatalf("expired lease should not count as held: %+v %v", got, err)
	}
	// Replacement operation's unexpired lease is not held for operation1.
	if err = os.WriteFile(filepath.Join(lock, "lease"), []byte(fmt.Sprintf("tok2\n%d\nother-op\n0\n", future)), 0600); err != nil {
		t.Fatal(err)
	}
	got, err = Read(ctx, h, "shop", "production", r.ID)
	if err != nil || got.LockHeld {
		t.Fatalf("other operation lease should not count as held: %+v %v", got, err)
	}
	// Manual lock never counts as ownership of operation1.
	if err = os.WriteFile(filepath.Join(lock, "lease"), []byte(fmt.Sprintf("tok3\n0\n%s\n1\n", r.ID)), 0600); err != nil {
		t.Fatal(err)
	}
	got, err = Read(ctx, h, "shop", "production", r.ID)
	if err != nil || got.LockHeld {
		t.Fatalf("manual lock should not count as held: %+v %v", got, err)
	}
	r.Services["web"] = "changed"
	r.State = "finished"
	r.Result = Result{Outcome: "partial", Changed: []string{"web"}, Unchanged: []string{"worker"}}
	if err = Save(ctx, h, "shop", "production", r); err != nil {
		t.Fatal(err)
	}
	got, err = Read(ctx, h, "shop", "production", r.ID)
	if err != nil || got.Outcome != "partial" || len(got.Changed) != 1 {
		t.Fatalf("%+v %v", got, err)
	}
	for _, id := range []string{"../escape", "a/b", "", "$(cmd)"} {
		r.ID = id
		if err = Save(ctx, h, "shop", "production", r); err == nil {
			t.Fatalf("accepted %q", id)
		}
	}
}
func TestPruneKeepsFifty(t *testing.T) {
	old := release.Root
	release.Root = filepath.Join(t.TempDir(), "yoho")
	t.Cleanup(func() { release.Root = old })
	h := &remote.Local{}
	ctx := context.Background()
	for i := 0; i < 52; i++ {
		r := Record{ID: fmt.Sprintf("op%d", i), Started: time.Unix(int64(i), 0), State: "finished", Result: Result{Outcome: "success"}}
		if err := Save(ctx, h, "shop", "production", r); err != nil {
			t.Fatal(err)
		}
	}
	counted := &countingHost{Host: h}
	if err := Prune(ctx, counted, "shop", "production", "op51"); err != nil {
		t.Fatal(err)
	}
	if counted.calls != 1 {
		t.Fatalf("pruning used %d remote commands", counted.calls)
	}
	files, err := os.ReadDir(Dir("shop", "production"))
	if err != nil || len(files) != 50 {
		t.Fatalf("files=%d %v", len(files), err)
	}
}

type countingHost struct {
	remote.Host
	calls int
}

func (h *countingHost) Run(ctx context.Context, c remote.Cmd) error {
	h.calls++
	return h.Host.Run(ctx, c)
}
func (h *countingHost) Output(ctx context.Context, c remote.Cmd) (string, error) {
	h.calls++
	return h.Host.Output(ctx, c)
}
