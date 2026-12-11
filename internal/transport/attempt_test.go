package transport

import (
	"context"
	"io"
	"strings"
	"testing"

	"github.com/yoho-build/yoho/internal/build"
	"github.com/yoho-build/yoho/internal/remote"
)

func TestAttemptImageRefAndForceLoadLocalRefs(t *testing.T) {
	longRef := "yoho/shop-production-web:" + strings.Repeat("z", 128)
	attempt := build.AttemptImageRef(longRef, "abcdef0123456789")
	_, tag, _ := strings.Cut(attempt, ":")
	if len(tag) > 40 {
		t.Fatalf("attempt tag too long (%d): %s", len(tag), attempt)
	}

	// With LocalRefs + ForceLoad:
	// - local inspect uses attempt tag (NOT final ref)
	// - server missing check inspects final ref
	// - pussh is skipped even when locally available
	// - docker save exports attempt tag, server script loads + retags + removes attempt tag
	finalRef := "yoho/shop-production-web:v1"
	attemptRef := build.AttemptImageRef(finalRef, "12345678")
	var execCalls []string
	execFn := func(_ context.Context, c Command) error {
		line := strings.Join(c.Argv, " ")
		execCalls = append(execCalls, line)
		switch {
		case strings.HasPrefix(line, "docker image inspect"):
			if strings.Contains(line, finalRef) {
				t.Errorf("local inspect used shared finalRef %s instead of attemptRef %s", finalRef, attemptRef)
			}
			_, _ = io.WriteString(c.Stdout, "sha256:newfp\n")
			return nil
		case strings.HasPrefix(line, "docker save --help"):
			return nil
		case strings.HasPrefix(line, "docker save"):
			if !strings.Contains(line, attemptRef) || strings.Contains(line, finalRef) {
				t.Errorf("docker save exported wrong ref: %s", line)
			}
			_, _ = c.Stdout.Write([]byte("tarbytes"))
			return nil
		case strings.HasPrefix(line, "docker pussh"):
			t.Errorf("pussh ran despite ForceLoad=true: %s", line)
		}
		return nil
	}
	var hostScripts []string
	h := &attemptFakeHost{
		onRun: func(c remote.Cmd) error {
			hostScripts = append(hostScripts, c.Script)
			if c.Stdin != nil {
				_, _ = io.ReadAll(c.Stdin)
			}
			return nil
		},
		onOut: func(c remote.Cmd) (string, error) {
			hostScripts = append(hostScripts, c.Script)
			return "sha256:oldfp", nil
		},
	}

	res, err := Push(context.Background(), PushOptions{
		Images:    []string{finalRef},
		Hosts:     []remote.Host{h},
		Mode:      "auto",
		ForceLoad: true,
		LocalRefs: map[string]string{finalRef: attemptRef},
		Exec:      execFn,
	})
	if err != nil {
		t.Fatalf("Push: %v", err)
	}
	if len(res) != 1 || res[0].Method != MethodLoad {
		t.Fatalf("res = %+v, want load", res)
	}
	joined := strings.Join(hostScripts, "\n---\n")
	if !strings.Contains(joined, "docker tag '"+attemptRef+"' '"+finalRef+"'") ||
		!strings.Contains(joined, "docker image rm '"+attemptRef+"'") {
		t.Fatalf("server load script missing retag/cleanup:\n%s", joined)
	}
}

func TestPreviewForceLoadMatchesExecutionForBothEngines(t *testing.T) {
	h := &remote.Local{HostName: "s1"}
	for _, engine := range []string{"docker", EngineContainer} {
		got, err := Preview(context.Background(), PushOptions{
			Hosts:     []remote.Host{h},
			Mode:      "auto",
			Engine:    engine,
			ForceLoad: true,
		})
		if err != nil {
			t.Fatalf("Preview(%s): %v", engine, err)
		}
		if d := got["s1"]; d.Mode != MethodLoad || !strings.Contains(d.Reason, "lock_ttl") {
			t.Fatalf("Preview(%s) with ForceLoad = %+v, want load/lock_ttl", engine, d)
		}
	}
}

type attemptFakeHost struct {
	remote.Host
	onRun func(remote.Cmd) error
	onOut func(remote.Cmd) (string, error)
}

func (h *attemptFakeHost) Name() string { return "s1" }
func (h *attemptFakeHost) Run(_ context.Context, c remote.Cmd) error {
	return h.onRun(c)
}
func (h *attemptFakeHost) Output(_ context.Context, c remote.Cmd) (string, error) {
	return h.onOut(c)
}
