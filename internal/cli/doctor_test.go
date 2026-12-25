package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/user"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/yoho-build/yoho/internal/audit"
	"github.com/yoho-build/yoho/internal/config"
	"github.com/yoho-build/yoho/internal/plan"
	"github.com/yoho-build/yoho/internal/proxy"
	"github.com/yoho-build/yoho/internal/release"
	"github.com/yoho-build/yoho/internal/remote"
	"github.com/yoho-build/yoho/internal/schedule"
	"github.com/yoho-build/yoho/internal/transport"
	"github.com/yoho-build/yoho/internal/ui"
)

// doctorFakeHost is a configurable fake remote.Host for doctor unit tests.
type doctorFakeHost struct {
	name  string
	files map[string][]byte
	out   func(cmd remote.Cmd) (string, error)
}

func (f *doctorFakeHost) Target() string { return "yoho@test" }

func (f *doctorFakeHost) Name() string {
	if f.name != "" {
		return f.name
	}
	return "primary"
}

func (f *doctorFakeHost) Run(_ context.Context, cmd remote.Cmd) error {
	if f.out != nil {
		_, err := f.out(cmd)
		return err
	}
	return nil
}

func (f *doctorFakeHost) Output(_ context.Context, cmd remote.Cmd) (string, error) {
	if f.out != nil {
		return f.out(cmd)
	}
	return "", nil
}

func (f *doctorFakeHost) WriteFile(_ context.Context, _ string, _ []byte, _ os.FileMode, _ bool) error {
	return errors.New("doctor must be read-only")
}

func (f *doctorFakeHost) ReadFile(_ context.Context, p string, _ bool) ([]byte, error) {
	if f.files != nil {
		if b, ok := f.files[p]; ok {
			return b, nil
		}
	}
	return nil, os.ErrNotExist
}

func (f *doctorFakeHost) Close() error { return nil }

func makeDoctorApp(t *testing.T, composeYAML string, mutate func(*config.Config)) *app {
	t.Helper()
	p := appDir(t, "compose", composeYAML)
	cfg, err := config.Load(p)
	if err != nil {
		t.Fatal(err)
	}
	cfg.Builder.Engine = "docker"
	if mutate != nil {
		mutate(cfg)
		b, err := json.Marshal(cfg)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	dest := cfg.Destinations["production"]
	return &app{
		g:        &globals{configPath: p},
		dir:      filepath.Dir(p),
		path:     p,
		cfg:      cfg,
		destName: "production",
		dest:     dest,
		ui:       ui.Discard(),
	}
}

func TestDoctorConfigCheck(t *testing.T) {
	oldRoot := release.Root
	t.Cleanup(func() { release.Root = oldRoot })

	t.Run("valid config", func(t *testing.T) {
		a := makeDoctorApp(t, "services:\n  web:\n    image: nginx\n    restart: unless-stopped\n", nil)
		_, fs := checkDoctorConfig(context.Background(), a)
		if len(fs) != 1 || fs[0].Severity != severityInfo || !strings.Contains(fs[0].Message, "config valid") {
			t.Fatalf("got %+v", fs)
		}
	})

	t.Run("stateful service without backup comes before non-stateful", func(t *testing.T) {
		src := `services:
  db:
    image: postgres:16
    restart: unless-stopped
    volumes: [pgdata:/var/lib/postgresql/data]
    x-yoho:
      stateful: true
  cache:
    image: redis:7
    restart: unless-stopped
    x-yoho:
      backup: {volumes: []}
volumes:
  pgdata: {}
`
		a := makeDoctorApp(t, src, nil)
		_, fs := checkDoctorConfig(context.Background(), a)
		var backupSubjects []string
		for _, f := range fs {
			if f.Check == "backup" {
				backupSubjects = append(backupSubjects, f.Subject)
				if f.Severity != severityWarning || f.Hint == "" {
					t.Errorf("backup finding should be warning with hint: %+v", f)
				}
			}
		}
		if len(backupSubjects) != 2 || backupSubjects[0] != "db" || backupSubjects[1] != "cache" {
			t.Fatalf("want [db cache], got %v (all: %+v)", backupSubjects, fs)
		}
	})

	t.Run("non-proxied service publishing public port", func(t *testing.T) {
		src := `services:
  api:
    image: nginx
    restart: unless-stopped
    ports: ["8080:8080", "127.0.0.1:9090:9090"]
`
		a := makeDoctorApp(t, src, nil)
		_, fs := checkDoctorConfig(context.Background(), a)
		found := false
		for _, f := range fs {
			if f.Check == "ports" && f.Subject == "api" && strings.Contains(f.Message, "8080:8080") && !strings.Contains(f.Message, "9090") {
				found = true
			}
		}
		if !found {
			t.Fatalf("expected public port warning for api, got %+v", fs)
		}
	})

	t.Run("missing secret key is an error", func(t *testing.T) {
		src := "services:\n  web: {image: nginx, restart: unless-stopped, x-yoho: {secrets: {API_KEY: MISSING}}}\n"
		a := makeDoctorApp(t, src, nil)
		_, fs := checkDoctorConfig(context.Background(), a)
		hasErr := false
		for _, f := range fs {
			if f.Severity == severityError && strings.Contains(f.Message, "MISSING") {
				hasErr = true
			}
		}
		if !hasErr {
			t.Fatalf("expected error finding for MISSING secret, got %+v", fs)
		}
	})
}

func TestDoctorScheduleMaxAge(t *testing.T) {
	for _, tc := range []struct {
		expr, fixture string
		gap           time.Duration
	}{
		{"Monday *-*-* 03:00:00", "weekly", 7 * 24 * time.Hour},
		{"Mon *-*-01..07 03:00:00", "monthly", 35 * 24 * time.Hour},
		{"*-*-* 1/3:00:00", "step", 3 * time.Hour},
		{"daily", "dst", 23 * time.Hour},
	} {
		t.Run(tc.fixture, func(t *testing.T) {
			recorded, err := os.ReadFile(filepath.Join("testdata", "systemd-calendar-"+tc.fixture+".txt"))
			if err != nil {
				t.Fatal(err)
			}
			h := &doctorFakeHost{out: func(c remote.Cmd) (string, error) {
				if !strings.Contains(c.Script, "--iterations=2 "+remote.Quote(tc.expr)) {
					t.Fatalf("wrong calendar command: %s", c.Script)
				}
				return string(recorded), nil
			}}
			got, fallback, err := scheduleMaxAge(context.Background(), h, tc.expr)
			if err != nil || fallback || got != 2*tc.gap+time.Hour {
				t.Fatalf("got %s, fallback=%v, err=%v", got, fallback, err)
			}
		})
	}
	for _, tc := range []struct {
		name, output      string
		commandErr        error
		fallback, wantErr bool
	}{
		{name: "unavailable", output: "yoho-systemd-analyze-unavailable\n", fallback: true},
		{name: "invalid calendar", commandErr: errors.New("Invalid argument"), wantErr: true},
		{name: "no future elapse", output: "Next elapse: never\n", wantErr: true},
		{name: "unreadable output", output: "", wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := &doctorFakeHost{out: func(remote.Cmd) (string, error) { return tc.output, tc.commandErr }}
			got, fallback, err := scheduleMaxAge(context.Background(), h, "daily")
			if (err != nil) != tc.wantErr || fallback != tc.fallback || (fallback && got != 8*24*time.Hour) {
				t.Fatalf("got %s %v %v", got, fallback, err)
			}
		})
	}
}

func TestDoctorBackupsAndDrill(t *testing.T) {
	oldRoot := release.Root
	t.Cleanup(func() { release.Root = oldRoot })
	release.Root = "/var/lib/yoho"

	now := time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)
	clockStr := fmt.Sprintf("%d.%09d", now.Unix(), now.Nanosecond())

	makeHost := func(jobName, sched, timerState string, state schedule.JobState, auditLines string) *doctorFakeHost {
		spec := schedule.Spec{
			Version: 1, App: "shop", Destination: "production", Job: jobName,
			Schedule: sched,
		}
		specBytes, _ := json.Marshal(spec)
		stateBytes, _ := json.Marshal(map[string]schedule.JobState{jobName: state})
		files := map[string][]byte{
			schedule.SpecPath("shop", "production", jobName): specBytes,
			schedule.StatePath("shop", "production"):         stateBytes,
		}
		return &doctorFakeHost{
			name:  "primary",
			files: files,
			out: func(cmd remote.Cmd) (string, error) {
				s := cmd.Script
				switch {
				case strings.Contains(s, "ls -1"):
					return fmt.Sprintf("shop-production-%s.json\n", jobName), nil
				case strings.Contains(s, "systemctl") && strings.Contains(s, "show"):
					return fmt.Sprintf("ActiveState=%s\nNextElapseUSecRealtime=tomorrow\nLastTriggerUSec=today\nResult=success\n", timerState), nil
				case strings.Contains(s, "systemd-analyze"):
					return "Next elapse: Sat 2026-11-21 03:00:00 UTC\nIter. #2: Sun 2026-11-22 03:00:00 UTC\n", nil
				case strings.Contains(s, "date -u +%s.%N"):
					return clockStr, nil
				case strings.Contains(s, "audit"):
					return auditLines, nil
				default:
					return "", nil
				}
			},
		}
	}

	okCode := 0
	failCode := 1
	drillRecord := func(at time.Time, exit *int, cleanup bool) string {
		r := audit.Record{
			Time: at, Run: "run1", Phase: audit.Finished,
			Command: "backup drill", App: "shop", Destination: "production", Exit: exit,
		}
		if cleanup {
			r.Args = map[string]any{"cleanup": true}
		}
		b, _ := r.Line()
		return string(b) + "\n"
	}

	t.Run("healthy backup and recent drill", func(t *testing.T) {
		a := makeDoctorApp(t, "services:\n  web: {image: nginx, restart: unless-stopped}\n", func(c *config.Config) {
			c.App = "shop"
			c.Backups = config.BackupsConfig{
				Targets: map[string]config.BackupTarget{"local": {Type: "archive", Repository: "/backups"}},
				Jobs:    map[string]config.BackupJob{"nightly": {Destination: "production", Target: "local", Schedule: "*-*-* 03:00:00"}},
			}
		})
		lastOK := now.Add(-6 * time.Hour)
		h := makeHost("nightly", "*-*-* 03:00:00", "active",
			schedule.JobState{LastRun: lastOK, LastSuccess: &lastOK, BackupID: "snap1"},
			drillRecord(now.Add(-10*24*time.Hour), &okCode, false),
		)
		fs := checkDoctorBackups(context.Background(), a, plan.NamedHost{Name: "primary", Host: h}, 0, true, now)
		for _, f := range fs {
			if f.Severity != severityInfo {
				t.Fatalf("expected only info findings, got %+v", fs)
			}
		}
		if len(fs) != 2 {
			t.Fatalf("expected 2 info findings (backup + drill), got %+v", fs)
		}
	})

	t.Run("stale backup and inactive timer and no valid drill", func(t *testing.T) {
		a := makeDoctorApp(t, "services:\n  web: {image: nginx, restart: unless-stopped}\n", func(c *config.Config) {
			c.App = "shop"
			c.Backups = config.BackupsConfig{
				Targets: map[string]config.BackupTarget{"local": {Type: "archive", Repository: "/backups"}},
				Jobs: map[string]config.BackupJob{
					"nightly": {Destination: "production", Target: "local", Schedule: "*-*-* 03:00:00"},
					"manual":  {Destination: "production", Target: "local"},
				},
			}
		})
		old := now.Add(-72 * time.Hour)
		// Only a failed drill and a --cleanup drill exist: neither counts as a successful drill.
		auditData := drillRecord(now.Add(-24*time.Hour), &failCode, false) + drillRecord(now.Add(-12*time.Hour), &okCode, true)
		h := makeHost("nightly", "*-*-* 03:00:00", "inactive",
			schedule.JobState{LastRun: now.Add(-1 * time.Hour), LastSuccess: &old, Error: "disk full"},
			auditData,
		)
		fs := checkDoctorBackups(context.Background(), a, plan.NamedHost{Name: "primary", Host: h}, 0, true, now)
		var hasStale, hasInactive, hasDrillWarn, hasManualWarn bool
		for _, f := range fs {
			if f.Check == "backup" && f.Severity == severityError && strings.Contains(f.Message, "older than") {
				hasStale = true
			}
			if f.Check == "backup" && f.Severity == severityError && strings.Contains(f.Message, "inactive") {
				hasInactive = true
			}
			if f.Check == "drill" && f.Severity == severityWarning && strings.Contains(f.Message, "no successful restore drill") {
				hasDrillWarn = true
			}
			if f.Check == "backup" && f.Severity == severityWarning && f.Subject == "manual" {
				hasManualWarn = true
			}
		}
		if !hasStale || !hasInactive || !hasDrillWarn || !hasManualWarn {
			t.Fatalf("missing expected findings: stale=%v inactive=%v drill=%v manual=%v\nall: %+v", hasStale, hasInactive, hasDrillWarn, hasManualWarn, fs)
		}
	})

	t.Run("never-success and stale drill (>90d) and max-age override", func(t *testing.T) {
		a := makeDoctorApp(t, "services:\n  web: {image: nginx, restart: unless-stopped}\n", func(c *config.Config) {
			c.App = "shop"
		})
		h := makeHost("nightly", "*-*-* 03:00:00", "active",
			schedule.JobState{},
			drillRecord(now.Add(-120*24*time.Hour), &okCode, false),
		)
		fs := checkDoctorBackups(context.Background(), a, plan.NamedHost{Name: "primary", Host: h}, 0, true, now)
		var hasNever, hasOldDrill bool
		for _, f := range fs {
			if f.Check == "backup" && f.Severity == severityError && strings.Contains(f.Message, "no successful Backup yet") {
				hasNever = true
			}
			if f.Check == "drill" && f.Severity == severityWarning && strings.Contains(f.Message, "last successful restore drill was on") {
				hasOldDrill = true
			}
		}
		if !hasNever || !hasOldDrill {
			t.Fatalf("want never-success and old drill warning, got %+v", fs)
		}
	})
}

func TestDoctorFirewall(t *testing.T) {
	a := makeDoctorApp(t, "services:\n  web: {image: nginx, restart: unless-stopped}\n", nil)

	t.Run("active ufw with required ports", func(t *testing.T) {
		h := &doctorFakeHost{
			name: "primary",
			out: func(cmd remote.Cmd) (string, error) {
				switch {
				case strings.Contains(cmd.Script, "id -u"):
					return "root", nil
				case strings.Contains(cmd.Script, "sshd -T"):
					return "port 22\n", nil
				case strings.Contains(cmd.Script, "ufw status"):
					return "Status: active\n\nTo Action From\n22/tcp ALLOW Anywhere\n80/tcp ALLOW Anywhere\n443/tcp ALLOW Anywhere\n", nil
				default:
					return "", nil
				}
			},
		}
		fs := checkDoctorFirewall(context.Background(), a, plan.NamedHost{Name: "primary", Host: h})
		if len(fs) != 1 || fs[0].Severity != severityInfo || !strings.Contains(fs[0].Message, "ok") {
			t.Fatalf("got %+v", fs)
		}
	})

	t.Run("inactive ufw", func(t *testing.T) {
		h := &doctorFakeHost{
			name: "primary",
			out: func(cmd remote.Cmd) (string, error) {
				switch {
				case strings.Contains(cmd.Script, "id -u"):
					return "root", nil
				case strings.Contains(cmd.Script, "ufw status"):
					return "Status: inactive\n", nil
				default:
					return "", nil
				}
			},
		}
		fs := checkDoctorFirewall(context.Background(), a, plan.NamedHost{Name: "primary", Host: h})
		if len(fs) != 1 || fs[0].Severity != severityWarning || !strings.Contains(fs[0].Message, "enable ufw") || fs[0].Hint == "" {
			t.Fatalf("got %+v", fs)
		}
	})

	t.Run("firewall disabled in config", func(t *testing.T) {
		off := false
		aOff := makeDoctorApp(t, "services:\n  web: {image: nginx, restart: unless-stopped}\n", func(c *config.Config) {
			c.Setup.Firewall = &off
		})
		fs := checkDoctorFirewall(context.Background(), aOff, plan.NamedHost{Name: "primary", Host: &doctorFakeHost{}})
		if len(fs) != 1 || fs[0].Severity != severityInfo || !strings.Contains(fs[0].Message, "skipped") {
			t.Fatalf("got %+v", fs)
		}
	})
}

func TestDoctorPublishedPorts(t *testing.T) {
	a := makeDoctorApp(t, "services:\n  web: {image: nginx, restart: unless-stopped}\n", nil)
	h := &doctorFakeHost{
		name: "primary",
		out: func(cmd remote.Cmd) (string, error) {
			return strings.Join([]string{
				proxy.ContainerName + "\t0.0.0.0:80->80/tcp, 0.0.0.0:443->443/tcp",
				"app-db-1\t0.0.0.0:5432->5432/tcp, :::5432->5432/tcp",
				"app-redis-1\t127.0.0.1:6379->6379/tcp",
				"app-worker-1\t",
			}, "\n"), nil
		},
	}
	fs := checkDoctorPublishedPorts(context.Background(), a, plan.NamedHost{Name: "primary", Host: h})
	if len(fs) != 1 {
		t.Fatalf("expected 1 finding (db only), got %+v", fs)
	}
	if fs[0].Severity != severityWarning || !strings.Contains(fs[0].Message, "app-db-1") || !strings.Contains(fs[0].Message, "0.0.0.0:5432->5432/tcp") {
		t.Fatalf("unexpected finding: %+v", fs[0])
	}
}

func TestDoctorDisk(t *testing.T) {
	a := makeDoctorApp(t, "services:\n  web: {image: nginx, restart: unless-stopped}\n", nil)

	t.Run("shared mount healthy", func(t *testing.T) {
		h := &doctorFakeHost{
			name: "primary",
			out: func(cmd remote.Cmd) (string, error) {
				// 100 GiB total, 40 GiB used, 60 GiB avail (in 1K blocks)
				return "docker\t/var/lib/docker\t/\t104857600\t41943040\t62914560\n" +
					"backup-cache\t/var/lib/yoho/backups/app/production/.restic-cache\t/\t104857600\t41943040\t62914560\n", nil
			},
		}
		fs := checkDoctorDisk(context.Background(), a, plan.NamedHost{Name: "primary", Host: h})
		if len(fs) != 1 || fs[0].Severity != severityInfo || !strings.Contains(fs[0].Message, "Docker data root and Backup cache") {
			t.Fatalf("got %+v", fs)
		}
	})

	t.Run("separate mounts warning and error", func(t *testing.T) {
		h := &doctorFakeHost{
			name: "primary",
			out: func(cmd remote.Cmd) (string, error) {
				// docker: 100 GiB total, 88 GiB used, 12 GiB avail -> warning (88% >= 85%)
				// backup-cache: 100 GiB total, 96 GiB used, 4 GiB avail -> error (96% >= 95%)
				return "docker\t/var/lib/docker\t/var/lib/docker\t104857600\t92274688\t12582912\n" +
					"backup-cache\t/mnt/backups/.restic-cache\t/mnt/backups\t104857600\t100663296\t4194304\n", nil
			},
		}
		fs := checkDoctorDisk(context.Background(), a, plan.NamedHost{Name: "primary", Host: h})
		if len(fs) != 2 {
			t.Fatalf("expected 2 findings, got %+v", fs)
		}
		if fs[0].Severity != severityWarning || fs[0].Hint == "" {
			t.Errorf("docker disk should warn: %+v", fs[0])
		}
		if fs[1].Severity != severityError || fs[1].Hint == "" {
			t.Errorf("backup-cache disk should error: %+v", fs[1])
		}
	})
}

func TestDoctorProxy(t *testing.T) {
	a := makeDoctorApp(t, "services:\n  web: {image: nginx, restart: unless-stopped}\n", nil)
	wantImg := proxy.Image(a.proxyConfig())

	cases := []struct {
		name       string
		inspectOut string
		needsProxy bool
		pinImage   string
		wantSev    string
		wantSubstr string
		wantHint   string
	}{
		{"running pinned", "abc|true|" + wantImg, true, "", severityInfo, "up to date", ""},
		{"running vulnerable <0.10.1", "abc|true|basecamp/kamal-proxy:v0.9.0", true, "", severityError, "GHSA-g5gj-723m-2f9x", "yoho proxy upgrade"},
		{"running vulnerable 0.10.1", "abc|true|basecamp/kamal-proxy:v0.10.1", true, "", severityError, "GHSA-g8jf-9mcc-x4f2", "yoho proxy upgrade"},
		{"running vulnerable 0.10.4", "abc|true|basecamp/kamal-proxy:v0.10.4", true, "", severityError, "GO-2026-7037..7052", "yoho proxy upgrade"},
		{"running pinned vulnerable", "abc|true|basecamp/kamal-proxy:v0.10.0", true, "basecamp/kamal-proxy:v0.10.0", severityError, "GHSA-g8jf-9mcc-x4f2", "proxy.image"},
		{"running safe older than pinned", "abc|true|basecamp/kamal-proxy:v0.10.5", true, "basecamp/kamal-proxy:v0.10.6", severityWarning, "pinned version", "yoho proxy upgrade"},
		{"running newer", "abc|true|basecamp/kamal-proxy:v9.9.9", true, "", severityInfo, "newer than pinned", ""},
		{"stopped with proxied service", "abc|false|" + wantImg, true, "", severityError, "stopped", ""},
		{"missing with proxied service", "", true, "", severityError, "not installed", ""},
		{"missing without proxied service", "", false, "", severityInfo, "no proxied Services", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			appCopy := *a
			cfgCopy := *a.cfg
			cfgCopy.Proxy.Image = tc.pinImage
			appCopy.cfg = &cfgCopy
			h := &doctorFakeHost{
				name: "primary",
				out: func(cmd remote.Cmd) (string, error) {
					return tc.inspectOut, nil
				},
			}
			fs := checkDoctorProxy(context.Background(), &appCopy, plan.NamedHost{Name: "primary", Host: h}, tc.needsProxy)
			if len(fs) != 1 || fs[0].Severity != tc.wantSev || !strings.Contains(fs[0].Message, tc.wantSubstr) {
				t.Fatalf("got %+v, want sev=%s substr=%q", fs, tc.wantSev, tc.wantSubstr)
			}
			if tc.wantHint != "" && !strings.Contains(fs[0].Hint, tc.wantHint) {
				t.Fatalf("got hint %q, want substr %q", fs[0].Hint, tc.wantHint)
			}
		})
	}
}

func TestDoctorPendingRotations(t *testing.T) {
	a := makeDoctorApp(t, "services:\n  web: {image: nginx, restart: unless-stopped}\n", nil)

	t.Run("none pending", func(t *testing.T) {
		h := &doctorFakeHost{name: "primary", out: func(remote.Cmd) (string, error) { return "", nil }}
		fs := checkDoctorPendingRotations(context.Background(), a, plan.NamedHost{Name: "primary", Host: h})
		if len(fs) != 1 || fs[0].Severity != severityInfo {
			t.Fatalf("got %+v", fs)
		}
	})

	t.Run("pending key", func(t *testing.T) {
		h := &doctorFakeHost{name: "primary", out: func(remote.Cmd) (string, error) { return "POSTGRES_PASSWORD\n", nil }}
		fs := checkDoctorPendingRotations(context.Background(), a, plan.NamedHost{Name: "primary", Host: h})
		if len(fs) != 1 || fs[0].Severity != severityError || !strings.Contains(fs[0].Message, "POSTGRES_PASSWORD") || !strings.Contains(fs[0].Hint, "--generated POSTGRES_PASSWORD") {
			t.Fatalf("got %+v", fs)
		}
	})
}

func TestDoctorTransport(t *testing.T) {
	cases := []struct {
		name       string
		builderLoc string
		mode       string
		pusshOK    bool
		driverJSON string
		wantSev    string
		wantSubstr string
	}{
		{"auto pussh ready", "local", "auto", true, `[["driver-type","io.containerd.snapshotter.v1"]]`, severityInfo, "transport: pussh"},
		{"auto missing pussh", "local", "auto", false, `[["driver-type","io.containerd.snapshotter.v1"]]`, severityInfo, "docker pussh"},
		{"auto missing containerd", "local", "auto", true, `[["Backing Filesystem","extfs"]]`, severityInfo, "containerd image store"},
		{"explicit pussh missing containerd", "local", "pussh", true, `[["Backing Filesystem","extfs"]]`, severityError, "unavailable"},
		{"explicit load", "local", "load", true, "", severityInfo, "full archive"},
		{"explicit registry", "local", "registry", false, "", severityInfo, "registry"},
		{"server builder", "server", "auto", false, "", severityInfo, "built on Server"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			a := makeDoctorApp(t, "services:\n  web: {image: nginx, restart: unless-stopped}\n", func(c *config.Config) {
				c.Builder.Location = tc.builderLoc
				c.Transport.Mode = tc.mode
			})
			h := &doctorFakeHost{
				name: "primary",
				out:  func(remote.Cmd) (string, error) { return tc.driverJSON, nil },
			}
			fs := checkDoctorTransport(context.Background(), a, plan.NamedHost{Name: "primary", Host: h}, tc.pusshOK, directShip{})
			if len(fs) != 1 || fs[0].Severity != tc.wantSev || !strings.Contains(fs[0].Message, tc.wantSubstr) {
				t.Fatalf("got %+v, want sev=%s substr=%q", fs, tc.wantSev, tc.wantSubstr)
			}
		})
	}
}

func TestDoctorEndToEndJSONAndExitCodes(t *testing.T) {
	oldRoot := release.Root
	t.Cleanup(func() { release.Root = oldRoot })

	compose := `services:
  web:
    image: nginx
    restart: unless-stopped
    healthcheck: {test: ["CMD", "true"]}
    x-yoho:
      proxy: {hosts: [app.example.com], port: 80}
`
	p := appDir(t, "compose", compose)
	wantProxyImg := proxy.Image(config.ProxyConfig{})

	run := func(t *testing.T, jsonOut bool, proxyRunning bool, pendingKey string) (string, error) {
		t.Helper()
		h := &doctorFakeHost{
			name: "primary",
			out: func(cmd remote.Cmd) (string, error) {
				s := cmd.Script
				switch {
				case strings.Contains(s, "ls -1"):
					return "", nil
				case strings.Contains(s, "generated"):
					return pendingKey, nil
				case strings.Contains(s, "id -u"):
					return "root", nil
				case strings.Contains(s, "sshd -T"):
					return "port 22\n", nil
				case strings.Contains(s, "ufw status"):
					return "Status: active\n22/tcp ALLOW Anywhere\n80/tcp ALLOW Anywhere\n443/tcp ALLOW Anywhere\n", nil
				case strings.Contains(s, "docker ps --filter"):
					return "", nil
				case strings.Contains(s, "df -Pk"):
					return "docker\t/var/lib/docker\t/\t104857600\t41943040\t62914560\n" +
						"backup-cache\t/var/lib/yoho/backups/app/production/.restic-cache\t/\t104857600\t41943040\t62914560\n", nil
				case strings.Contains(s, "container inspect"):
					if proxyRunning {
						return "abc|true|" + wantProxyImg, nil
					}
					return "abc|false|" + wantProxyImg, nil
				case strings.Contains(s, "DriverStatus"):
					return `[["driver-type","io.containerd.snapshotter.v1"]]`, nil
				default:
					return "", nil
				}
			},
		}
		g := &globals{configPath: p, json: jsonOut}
		cmd := doctorCmd(g)
		var buf bytes.Buffer
		cmd.SetOut(&buf)
		cmd.SetErr(&buf)
		cmd.SilenceErrors, cmd.SilenceUsage = true, true
		cmd.SetContext(context.Background())
		err := runDoctor(cmd, g, doctorOptions{
			connect: func(_ context.Context, _ *app) ([]plan.NamedHost, func(), error) {
				return []plan.NamedHost{{Name: "primary", Host: h}}, func() {}, nil
			},
			localExec: func(_ context.Context, _ transport.Command) error { return nil },
			now:       func() time.Time { return time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC) },
		})
		return buf.String(), err
	}

	t.Run("healthy exits 0 and emits findings then doctor summary", func(t *testing.T) {
		out, err := run(t, true, true, "")
		if exitCodeOf(err) != 0 {
			t.Fatalf("want exit 0, got %d (%v)\n%s", exitCodeOf(err), err, out)
		}
		lines := strings.Split(strings.TrimSpace(out), "\n")
		var findings int
		var last map[string]any
		for _, line := range lines {
			var ev map[string]any
			if err := json.Unmarshal([]byte(line), &ev); err != nil {
				t.Fatalf("invalid NDJSON %q: %v", line, err)
			}
			if ev["event"] == "finding" {
				findings++
			}
			last = ev
		}
		if findings == 0 {
			t.Fatalf("expected finding events:\n%s", out)
		}
		if last["event"] != "doctor" || last["ok"] != true || last["errors"] != float64(0) {
			t.Fatalf("unexpected closing event: %v", last)
		}
	})

	t.Run("errors exit 1 and report error count", func(t *testing.T) {
		out, err := run(t, true, false, "POSTGRES_PASSWORD\n")
		if exitCodeOf(err) != 1 {
			t.Fatalf("want exit 1, got %d (%v)\n%s", exitCodeOf(err), err, out)
		}
		lines := strings.Split(strings.TrimSpace(out), "\n")
		var last map[string]any
		if err := json.Unmarshal([]byte(lines[len(lines)-1]), &last); err != nil {
			t.Fatalf("invalid closing NDJSON: %v", err)
		}
		if last["event"] != "doctor" || last["ok"] != false || last["errors"].(float64) < 2 {
			t.Fatalf("unexpected closing event: %v\nfull:\n%s", last, out)
		}
	})

	t.Run("human output includes findings and summary", func(t *testing.T) {
		out, err := run(t, false, false, "")
		if exitCodeOf(err) != 1 {
			t.Fatalf("want exit 1, got %d", exitCodeOf(err))
		}
		if !strings.Contains(out, "Doctor (production):") || !strings.Contains(out, "hint:") {
			t.Fatalf("unexpected human output:\n%s", out)
		}
	})
}

func TestDoctorMissingScheduledBackupAndUnreadableTimer(t *testing.T) {
	a := makeDoctorApp(t, "services:\n  web: {image: nginx, restart: unless-stopped}\n", func(c *config.Config) {
		c.App = "shop"
		c.Backups.Jobs = map[string]config.BackupJob{"nightly": {Destination: "production", Schedule: "daily"}}
	})
	h := &doctorFakeHost{}
	fs := checkDoctorBackups(context.Background(), a, plan.NamedHost{Name: "primary", Host: h}, 48*time.Hour, false, time.Now())
	found := false
	for _, f := range fs {
		if f.Subject == "nightly" && strings.Contains(f.Message, "not installed") {
			found = f.Severity == severityError && strings.Contains(f.Hint, "yoho schedule install")
		}
	}
	if !found || exitCodeOf(emitDoctorResults(a, fs)) != 1 {
		t.Fatalf("missing job must fail doctor: %+v", fs)
	}

	spec, _ := json.Marshal(schedule.Spec{App: "shop", Destination: "production", Job: "nightly", Schedule: "daily"})
	now := time.Now().UTC().Truncate(time.Second)
	state, _ := json.Marshal(map[string]schedule.JobState{"nightly": {LastSuccess: &now}})
	h.files = map[string][]byte{schedule.SpecPath("shop", "production", "nightly"): spec, schedule.StatePath("shop", "production"): state}
	h.out = func(c remote.Cmd) (string, error) {
		switch {
		case strings.Contains(c.Script, "ls -1"):
			return "shop-production-nightly.json\n", nil
		case strings.Contains(c.Script, "systemctl"):
			return "", errors.New("show failed")
		case strings.Contains(c.Script, "date -u"):
			return fmt.Sprintf("%d.000000000\n", now.Unix()), nil
		}
		return "", nil
	}
	fs = checkDoctorBackups(context.Background(), a, plan.NamedHost{Name: "primary", Host: h}, 48*time.Hour, false, now)
	for _, f := range fs {
		if f.Subject == "nightly" && f.Message == "timer state unreadable" && f.Severity == severityWarning {
			return
		}
	}
	t.Fatalf("missing unreadable timer warning: %+v", fs)
}

func TestDoctorDrillScansAllHistoryAndPairsRuns(t *testing.T) {
	a := makeDoctorApp(t, "services:\n  web: {image: nginx}\n", nil)
	now := time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)
	var log strings.Builder
	add := func(r audit.Record) {
		b, err := r.Line()
		if err != nil {
			t.Fatal(err)
		}
		log.Write(b)
		log.WriteByte('\n')
	}
	zero := 0
	add(audit.Record{Time: now.Add(-48 * time.Hour), Run: "good", Command: "backup drill", Phase: audit.Started})
	add(audit.Record{Time: now.Add(-47 * time.Hour), Run: "good", Command: "backup drill", Phase: audit.Finished, Exit: &zero})
	add(audit.Record{Time: now.Add(-24 * time.Hour), Run: "cleanup", Command: "backup drill", Phase: audit.Started, Args: map[string]any{"cleanup": true}})
	for i := 0; i < 600; i++ {
		add(audit.Record{Time: now.Add(-12 * time.Hour), Run: fmt.Sprint(i), Command: "deploy", Phase: audit.Finished, Exit: &zero})
	}
	add(audit.Record{Time: now.Add(-time.Hour), Run: "cleanup", Command: "backup drill", Phase: audit.Finished, Exit: &zero})
	h := &doctorFakeHost{out: func(c remote.Cmd) (string, error) {
		if strings.Contains(c.Script, "tail -n") || !strings.Contains(c.Script, "cat ") {
			t.Fatalf("audit scan truncated history: %s", c.Script)
		}
		return log.String(), nil
	}}
	f := checkDoctorDrill(context.Background(), a, plan.NamedHost{Name: "primary", Host: h}, now)
	if f.Severity != severityInfo || !strings.Contains(f.Message, "2026-11-18") {
		t.Fatalf("wrong successful drill: %+v", f)
	}
}

func TestDoctorSwarmPublishedPorts(t *testing.T) {
	a := makeDoctorApp(t, "services:\n  api:\n    image: nginx\n    ports: ['127.0.0.1:8080:80', '192.0.2.1:9090:90']\n", func(c *config.Config) {
		d := c.Destinations["production"]
		d.Runtime = "swarm"
		c.Destinations["production"] = d
	})
	_, fs := checkDoctorConfig(context.Background(), a)
	found := false
	for _, f := range fs {
		if f.Check == "ports" && strings.Contains(f.Message, "8080:80") && strings.Contains(f.Message, "9090:90") {
			found = true
			if strings.Contains(f.Hint, "127.0.0.1") || !strings.Contains(f.Message, "Swarm ingress") {
				t.Fatalf("incorrect Swarm guidance: %+v", f)
			}
		}
	}
	if !found {
		t.Fatalf("missed interface-specific Swarm ports: %+v", fs)
	}
	h := &doctorFakeHost{out: func(c remote.Cmd) (string, error) {
		if !strings.Contains(c.Script, "docker service ls --filter 'label=com.docker.stack.namespace="+a.project()+"'") || strings.Contains(c.Script, "docker ps") {
			t.Fatalf("wrong Swarm query: %s", c.Script)
		}
		return "app_api\t*:8080->80/tcp, *:9090->90/tcp\n", nil
	}}
	fs = checkDoctorPublishedPorts(context.Background(), a, plan.NamedHost{Name: "primary", Host: h})
	if len(fs) != 1 || !strings.Contains(fs[0].Message, "8080") || strings.Contains(fs[0].Hint, "127.0.0.1") {
		t.Fatalf("wrong live Swarm finding: %+v", fs)
	}
}

func TestDoctorDiskReservedSpaceAndNoAvailableSpace(t *testing.T) {
	a := makeDoctorApp(t, "services:\n  web: {image: nginx}\n", nil)
	for _, tc := range []struct{ name, df, severity, pct string }{
		{"reserved blocks", "104857600\t96468992\t4194304", severityError, "96%"},
		{"small full volume", "1024\t0\t0", severityError, "100%"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := &doctorFakeHost{out: func(remote.Cmd) (string, error) { return "docker\t/data\t/data\t" + tc.df + "\n", nil }}
			fs := checkDoctorDisk(context.Background(), a, plan.NamedHost{Name: "primary", Host: h})
			if len(fs) != 1 || fs[0].Severity != tc.severity || !strings.Contains(fs[0].Message, tc.pct) {
				t.Fatalf("wrong disk finding: %+v", fs)
			}
		})
	}
}

func TestDoctorContainerTransportAndLocalPussh(t *testing.T) {
	for _, mode := range []string{"auto", "load", "pussh", "registry"} {
		t.Run(mode, func(t *testing.T) {
			a := makeDoctorApp(t, "services:\n  web: {build: .}\n", func(c *config.Config) { c.Builder.Engine = "container"; c.Transport.Mode = mode })
			h := &doctorFakeHost{out: func(remote.Cmd) (string, error) {
				t.Fatal("Apple container should not probe Docker store")
				return "", nil
			}}
			fs := checkDoctorTransport(context.Background(), a, plan.NamedHost{Name: "primary", Host: h}, true, directShip{})
			if len(fs) != 1 {
				t.Fatal(fs)
			}
			if mode == "auto" {
				if fs[0].Severity != severityInfo || !strings.Contains(fs[0].Message, "layer-aware pull over SSH tunnel (Apple container)") || strings.Contains(fs[0].Hint, "pussh") {
					t.Fatal(fs)
				}
			} else if mode == "load" {
				if fs[0].Severity != severityInfo || !strings.Contains(fs[0].Message, "full archive (Apple container; configured transport.mode: load)") || !strings.Contains(fs[0].Hint, "transport.mode: auto") || strings.Contains(fs[0].Hint, "pussh") {
					t.Fatal(fs)
				}
			} else if fs[0].Severity != severityError || !strings.Contains(fs[0].Message, "needs images in the local Docker") {
				t.Fatal(fs)
			}
		})
	}
	a := makeDoctorApp(t, "services:\n  web: {build: .}\n", func(c *config.Config) { c.Transport.Mode = "pussh" })
	fs := checkDoctorTransport(context.Background(), a, plan.NamedHost{Name: "local", Host: &remote.Local{}}, true, directShip{})
	if len(fs) != 1 || fs[0].Severity != severityError || !strings.Contains(fs[0].Message, "no ssh target") {
		t.Fatalf("local pussh: %+v", fs)
	}
}

func TestDoctorInvalidMaxAgeJSON(t *testing.T) {
	oldRoot := release.Root
	t.Cleanup(func() { release.Root = oldRoot })
	p := appDir(t, "compose", "services:\n  web: {image: nginx}\n")
	for _, age := range []string{"0", "-1h", "invalid"} {
		t.Run(age, func(t *testing.T) {
			g := &globals{configPath: p, json: true}
			cmd := doctorCmd(g)
			var out bytes.Buffer
			cmd.SetOut(&out)
			cmd.SetErr(&out)
			cmd.SetArgs([]string{"--max-age", age})
			cmd.SilenceErrors = true
			cmd.SilenceUsage = true
			err := cmd.Execute()
			if exitCodeOf(err) != 1 {
				t.Fatalf("got %v", err)
			}
			var events []map[string]any
			for _, line := range strings.Split(strings.TrimSpace(out.String()), "\n") {
				var ev map[string]any
				if err := json.Unmarshal([]byte(line), &ev); err != nil {
					t.Fatal(err)
				}
				events = append(events, ev)
			}
			if len(events) != 2 || events[0]["event"] != "finding" || events[1]["event"] != "doctor" || events[1]["destination"] != "production" || events[1]["ok"] != false {
				t.Fatalf("bad JSON: %s", out.String())
			}
		})
	}
}

func TestDoctorOfflineValidationContinuesAfterSecretKeysError(t *testing.T) {
	a := makeDoctorApp(t, "services:\n  db:\n    image: postgres\n    x-yoho: {stateful: true}\n", nil)
	if err := os.MkdirAll(filepath.Join(a.dir, ".yoho", "secrets"), 0700); err != nil {
		t.Fatal(err)
	}
	_, fs := checkDoctorConfig(context.Background(), a)
	var secretError, backupWarning bool
	for _, f := range fs {
		if f.Check == "config" && f.Severity == severityError && strings.Contains(f.Message, "secrets") {
			secretError = true
		}
		if f.Check == "backup" && f.Subject == "db" {
			backupWarning = true
		}
	}
	if !secretError || !backupWarning {
		t.Fatalf("validation stopped on secret key error: %+v", fs)
	}
}

func TestDoctorValidatesPreviewTemplate(t *testing.T) {
	g := previewFixture(t, "")
	writePreviewTestFile(t, filepath.Join(filepath.Dir(g.configPath), "compose.staging.yaml"), "services:\n  api:\n    image: nginx\n    x-yoho:\n      proxy: {hosts: [api.example.com], port: 80}\n")
	cmd := doctorCmd(g)
	cmd.SetContext(context.Background())
	a, err := g.load(cmd)
	if err != nil {
		t.Fatal(err)
	}
	_, fs := checkDoctorConfig(context.Background(), a)
	for _, f := range fs {
		if f.Severity == severityError && strings.Contains(f.Message, "{service}") {
			return
		}
	}
	t.Fatalf("doctor missed invalid preview: %+v", fs)
}

func TestDoctorSkipsProxyAfterComposeLoadFailure(t *testing.T) {
	oldRoot := release.Root
	t.Cleanup(func() { release.Root = oldRoot })
	p := appDir(t, "compose", "services: [invalid")
	g := &globals{configPath: p, json: true}
	cmd := doctorCmd(g)
	cmd.SetContext(context.Background())
	var out bytes.Buffer
	cmd.SetOut(&out)
	h := &doctorFakeHost{out: func(c remote.Cmd) (string, error) {
		if strings.Contains(c.Script, "container inspect") {
			t.Fatal("Proxy should be skipped")
		}
		return "", nil
	}}
	err := runDoctor(cmd, g, doctorOptions{connect: func(context.Context, *app) ([]plan.NamedHost, func(), error) {
		return []plan.NamedHost{{Name: "primary", Host: h}}, func() {}, nil
	}, localExec: func(context.Context, transport.Command) error { return nil }})
	if exitCodeOf(err) != 1 || !strings.Contains(out.String(), "Proxy check skipped") || strings.Contains(out.String(), "no proxied Services") {
		t.Fatalf("misleading proxy after config failure: %v\n%s", err, out.String())
	}
}

func TestDoctorAutoEngineOnAppleSilicon(t *testing.T) {
	if runtime.GOOS != "darwin" || runtime.GOARCH != "arm64" {
		t.Skip("Apple silicon engine selection")
	}
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "container"), []byte("#!/bin/sh\nexit 0\n"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)
	a := makeDoctorApp(t, "services:\n  web: {build: .}\n", func(c *config.Config) { c.Builder.Engine = "auto"; c.Transport.Mode = "auto" })
	h := &doctorFakeHost{out: func(remote.Cmd) (string, error) {
		t.Fatal("auto Apple container should not probe Docker")
		return "", nil
	}}
	fs := checkDoctorTransport(context.Background(), a, plan.NamedHost{Name: "primary", Host: h}, true, directShip{})
	if len(fs) != 1 || fs[0].Severity != severityInfo || !strings.Contains(fs[0].Message, "layer-aware pull over SSH tunnel (Apple container)") {
		t.Fatalf("auto engine: %+v", fs)
	}
}

func TestDoctorRootOwnershipCheck(t *testing.T) {
	a := makeDoctorApp(t, "services:\n  web: {image: nginx}\n", nil)
	h := &doctorFakeHost{out: func(c remote.Cmd) (string, error) {
		if strings.Contains(c.Script, "yoho_check yoho_path") {
			return "mismatch\troot\tyoho\t/var/lib/yoho\towner\tdrwx------\t/var/lib/yoho\n", nil
		}
		return "", nil
	}}
	fs := checkDoctorRootOwnership(context.Background(), a, plan.NamedHost{Name: "primary", Host: h, Server: config.Server{SSH: "root@203.0.113.10"}})
	if len(fs) != 1 || fs[0].Check != "root" || fs[0].Severity != severityError ||
		!strings.Contains(fs[0].Message, "owned by yoho") || !strings.Contains(fs[0].Hint, "yoho@203.0.113.10") ||
		strings.Contains(fs[0].Hint, "chown -R") {
		t.Fatalf("unexpected root ownership findings: %+v", fs)
	}
	hOK := &doctorFakeHost{}
	if fs := checkDoctorRootOwnership(context.Background(), a, plan.NamedHost{Name: "primary", Host: hOK}); len(fs) != 0 {
		t.Fatalf("expected no findings when owner matches: %+v", fs)
	}

	// checkDoctorDrill surfaces ownership hint on unsafe audit log path.
	hUnsafe := &doctorFakeHost{out: func(c remote.Cmd) (string, error) {
		return "", errors.New("unsafe audit log path: /var/lib/yoho/audit")
	}}
	f := checkDoctorDrill(context.Background(), a, plan.NamedHost{Name: "primary", Host: hUnsafe}, time.Now())
	if !strings.Contains(f.Hint, "owned by root or the connecting SSH user") {
		t.Fatalf("expected ownership hint, got %+v", f)
	}

	// Actionable hints for backup/restore/hintFor.
	errBackup := errors.New("unsafe Backup path: /var/lib/yoho")
	errAudit := errors.New("unsafe audit log path: /var/lib/yoho/audit")
	for name, hstr := range map[string]string{
		"backupHint":  backupHint(errBackup),
		"restoreHint": restoreHint(errBackup),
		"hintFor":     hintFor(errAudit, "default"),
	} {
		if !strings.Contains(hstr, "owned by root or the connecting SSH user") {
			t.Errorf("%s: missing ownership hint: %q", name, hstr)
		}
	}
}

func TestRootOwnershipHintNeverChownsToRootForNonRootSetupUser(t *testing.T) {
	r := release.Root
	pr := func(cur, owner, p, kind string) rootProblem {
		return rootProblem{cur: cur, owner: owner, path: p, kind: kind, mode: "drwxrwx---", realRoot: r}
	}
	// SSH as root against a yoho-owned tree: connect as yoho, no chown at all.
	h := rootOwnershipHint("primary", "root@203.0.113.10:2222", pr("root", "yoho", r, "owner"), "yoho")
	if !strings.Contains(h, "servers.primary.ssh to yoho@203.0.113.10:2222") || strings.Contains(h, "chown -R") || !strings.Contains(h, "Do not chown") {
		t.Fatalf("hint = %q", h)
	}
	// SSH as root, whatever the owner or place: connect as setup.user first,
	// never chown (not even outside <root>, such as the deploy user's home).
	for _, path := range []string{r + "/audit", "/home/yoho"} {
		h = rootOwnershipHint("primary", "root@203.0.113.10", pr("root", "olduser", path, "owner"), "yoho")
		if !strings.Contains(h, "connect as setup.user") || strings.Contains(h, "chown -R") || strings.Contains(h, "owned by root") {
			t.Fatalf("hint = %q", h)
		}
	}
	// The App directory link is never chowned to root.
	for _, kind := range []string{"applink", "applink-owner"} {
		if h = rootOwnershipHint("primary", "yoho@h", pr("yoho", "yoho", r+"/apps/shop/production", kind), "yoho"); strings.Contains(h, "chown -h root") || !strings.Contains(h, "never") {
			t.Fatalf("%s hint = %q", kind, h)
		}
	}
	// Connected as setup.user, a subdirectory still owned by an old user.
	h = rootOwnershipHint("primary", "deploy@203.0.113.10", pr("deploy", "olduser", r+"/audit", "owner"), "deploy")
	if !strings.Contains(h, r+"/audit is owned by olduser") || !strings.Contains(h, "chown -R deploy") || strings.Contains(h, "connect as") {
		t.Fatalf("hint = %q", h)
	}
	// chown -R targets the physical root, never a <root> symlink.
	p := pr("deploy", "olduser", r+"/audit", "owner")
	p.realRoot = "/srv/yoho-data"
	if h = rootOwnershipHint("primary", "deploy@h", p, "deploy"); !strings.Contains(h, "chown -R deploy /srv/yoho-data") {
		t.Fatalf("hint = %q", h)
	}
	// Mode problems get chmod, not chown.
	if h = rootOwnershipHint("primary", "yoho@h", pr("yoho", "yoho", r+"/audit", "mode"), "yoho"); !strings.Contains(h, "chmod go-w "+r+"/audit") || strings.Contains(h, "chown") {
		t.Fatalf("hint = %q", h)
	}
	if h = rootOwnershipHint("primary", "yoho@h", pr("yoho", "yoho", r+"/backups/shop/production", "mode-private"), "yoho"); !strings.Contains(h, "chmod 0700") || strings.Contains(h, "chown") {
		t.Fatalf("hint = %q", h)
	}
	// Links are never chown -R'd through.
	if h = rootOwnershipHint("primary", "yoho@h", pr("yoho", "yoho", r, "link"), "yoho"); !strings.Contains(h, "chown -h root") || strings.Contains(h, "chown -R") {
		t.Fatalf("hint = %q", h)
	}
	// setup.user root: root is the right owner.
	if h = rootOwnershipHint("primary", "yoho@203.0.113.10", pr("yoho", "olduser", r, "owner"), "root"); !strings.Contains(h, "root@203.0.113.10") || strings.Contains(h, "chown -R yoho") {
		t.Fatalf("hint = %q", h)
	}
	if uh := unsafePathHint(errors.New("unsafe Backup path: /var/lib/yoho")); strings.Contains(uh, "chown -R root") || !strings.Contains(uh, "setup.user") {
		t.Fatalf("unsafe path hint = %q", uh)
	}
}

// TestDoctorRootOwnershipScript runs the real check script: the same paths
// in the same role as the real operations, mode vs owner vs link problems.
func TestDoctorRootOwnershipScript(t *testing.T) {
	me, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}
	a := makeDoctorApp(t, "services:\n  web: {image: nginx}\n", func(c *config.Config) { c.Setup.User = me.Username })
	base := t.TempDir()
	if err := os.Chmod(base, 0o700); err != nil {
		t.Fatal(err)
	}
	old := release.Root
	t.Cleanup(func() { release.Root = old })
	run := func() []doctorFinding {
		return checkDoctorRootOwnership(context.Background(), a, plan.NamedHost{Name: "primary", Host: &remote.Local{}, Server: config.Server{SSH: "yoho@203.0.113.10"}})
	}

	real := filepath.Join(base, "real")
	backupDir := filepath.Join(real, "backups", a.cfg.App, a.destName)
	for _, d := range []string{filepath.Join(real, "apps"), filepath.Join(real, "audit"), backupDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	release.Root = real
	if fs := run(); len(fs) != 0 {
		t.Fatalf("clean root reported: %+v", fs)
	}
	// Nothing created yet below <root> is fine too (paths are created later).
	release.Root = filepath.Join(base, "fresh")
	if fs := run(); len(fs) != 0 {
		t.Fatalf("missing root reported: %+v", fs)
	}
	release.Root = real

	// A group-writable parent of the audit directory: a mode problem, chmod.
	chmod := func(p string, m os.FileMode) {
		t.Helper()
		if err := os.Chmod(p, m); err != nil {
			t.Fatal(err)
		}
	}
	chmod(filepath.Join(real, "audit"), 0o770)
	if fs := run(); len(fs) != 1 || !strings.Contains(fs[0].Message, filepath.Join(real, "audit")+" is group- or other-writable (drwxrwx---") || !strings.Contains(fs[0].Hint, "chmod go-w") {
		t.Fatalf("mode problem: %+v", fs)
	}

	// The raw output is one line of exactly seven fields (printf format and
	// arguments agree; a mismatch makes printf repeat the format).
	raw, err := (&remote.Local{}).Output(context.Background(), remote.Cmd{Script: rootOwnershipScript(a)})
	if err != nil {
		t.Fatal(err)
	}
	raw = strings.TrimSpace(raw)
	if f := strings.Split(raw, "\t"); strings.Contains(raw, "\n") || len(f) != 7 || f[4] != "mode" || f[6] == "" {
		t.Fatalf("raw output %q", raw)
	}
	chmod(filepath.Join(real, "audit"), 0o700)

	// The per-App Backup directory must be private, as Backup staging requires.
	chmod(backupDir, 0o755)
	if fs := run(); len(fs) != 1 || !strings.Contains(fs[0].Message, backupDir+" must be private") || !strings.Contains(fs[0].Hint, "chmod 0700") {
		t.Fatalf("private Backup dir: %+v", fs)
	}
	chmod(backupDir, 0o700)

	// <root> not searchable: everything below is hidden, so report it.
	if os.Geteuid() != 0 {
		chmod(real, 0o600)
		if fs := run(); len(fs) != 1 || !strings.Contains(fs[0].Message, real+" (drw-------") || !strings.Contains(fs[0].Message, "not accessible") {
			t.Fatalf("unsearchable root: %+v", fs)
		}
		chmod(real, 0o700)
	}

	// The canonical App link: its target's problem is reported, not the link.
	target := filepath.Join(base, "appdir")
	if err := os.MkdirAll(target, 0o700); err != nil {
		t.Fatal(err)
	}
	chmod(target, 0o770)
	appLink := release.AppDir(a.cfg.App, a.destName)
	if err := os.MkdirAll(filepath.Dir(appLink), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, appLink); err != nil {
		t.Fatal(err)
	}
	if fs := run(); len(fs) != 1 || !strings.Contains(fs[0].Message, target+" is group- or other-writable") || strings.Contains(fs[0].Hint, "chown -h root") {
		t.Fatalf("app_dir link target: %+v", fs)
	}
	chmod(target, 0o700)
	if fs := run(); len(fs) != 1 || !strings.Contains(fs[0].Message, "App directory link "+appLink) || strings.Contains(fs[0].Hint, "chown -h root") {
		t.Fatalf("app_dir link without marker: %+v", fs)
	}
	if err := os.Remove(appLink); err != nil {
		t.Fatal(err)
	}

	// A <root> symlink not owned by root is refused, as safepath refuses it
	// (root-owned links are accepted as ancestors), and never chown -R'd.
	link := filepath.Join(base, "link")
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	release.Root = link
	if fs := run(); len(fs) != 1 || !strings.Contains(fs[0].Message, link+" is a symlink") || strings.Contains(fs[0].Hint, "chown -R") {
		t.Fatalf("symlinked root: %+v", fs)
	}
}

func TestRestoreHintKeepsEmergencyGuidanceFirst(t *testing.T) {
	err := errors.New("unsafe Backup path: /var/lib/yoho/x; isolation cleanup failed: ssh lost; verify and manually stop this App's Services immediately")
	h := restoreHint(err)
	if !strings.HasPrefix(h, "verify and manually stop") || !strings.Contains(h, "owned by root or the connecting SSH user") {
		t.Fatalf("hint = %q", h)
	}
	err = errors.New("unsafe Backup path: /var/lib/yoho/x (Services left stopped; no data rollback)")
	if h = restoreHint(err); !strings.HasPrefix(h, "Services stay stopped") || !strings.Contains(h, "also:") {
		t.Fatalf("hint = %q", h)
	}
}

func TestDoctorDirectShipProbe(t *testing.T) {
	builder := &doctorFakeHost{name: "builder"}
	for _, tc := range []struct {
		name     string
		direct   config.BuilderDirect
		probeErr error
		wantSev  string
		wantMsg  string
		wantHint string
		probes   int
	}{
		{"auto probe ok", config.DirectAuto, nil, severityInfo, "(direct ship auto); probe ok", "", 1},
		{"auto probe fail", config.DirectAuto, errors.New("ssh failed"), severityWarning, "deploys ship every Server's images through this machine", "yoho builder check", 1},
		{"on probe fail", config.DirectOn, errors.New("ssh failed"), severityError, "unavailable: ssh failed", "yoho builder check", 1},
		{"off never probes", config.DirectOff, errors.New("should not run"), severityInfo, "relayed through local machine", "", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := makeDoctorApp(t, "services:\n  web: {image: nginx, restart: unless-stopped}\n", func(c *config.Config) {
				c.Builder.Location = "remote"
				c.Builder.Remote = "build@203.0.113.20"
				c.Builder.Direct = tc.direct
			})
			called := 0
			ship := directShip{builder: builder, probe: func(_ context.Context, src, dst remote.Host) error {
				called++
				if src.Name() != "builder" || dst.Name() != "primary" {
					t.Fatalf("probe %s -> %s", src.Name(), dst.Name())
				}
				return tc.probeErr
			}}
			fs := checkDoctorTransport(context.Background(), a, plan.NamedHost{Name: "primary", Host: &doctorFakeHost{name: "primary"}}, false, ship)
			if called != tc.probes {
				t.Fatalf("probe calls %d, want %d", called, tc.probes)
			}
			got := fs[0]
			if tc.probeErr != nil && tc.direct != config.DirectOff {
				if len(fs) != 2 || fs[0].Severity != severityInfo {
					t.Fatalf("mode finding: %+v", fs)
				}
				got = fs[1]
			} else if len(fs) != 1 {
				t.Fatalf("got %+v", fs)
			}
			if got.Check != "transport" || got.Severity != tc.wantSev || got.Subject != "primary" || !strings.Contains(got.Message, tc.wantMsg) {
				t.Fatalf("got %+v", fs)
			}
			if tc.direct == config.DirectOn && tc.probeErr != nil && strings.Contains(got.Message, "images ship through this machine") {
				t.Fatalf("required direct ship should not describe the fallback: %+v", got)
			}
			if tc.wantHint == "" && got.Hint != "" || tc.wantHint != "" && !strings.Contains(got.Hint, tc.wantHint) {
				t.Fatalf("hint %q", got.Hint)
			}
		})
	}
}

func TestDoctorBuilderConnectReportedOnce(t *testing.T) {
	oldRoot := release.Root
	t.Cleanup(func() { release.Root = oldRoot })
	imageOnly := "services:\n  web: {image: nginx, restart: unless-stopped}\n"
	withBuild := "services:\n  web:\n    build: .\n    restart: unless-stopped\n"
	write := func(t *testing.T, compose, extra string) string {
		t.Helper()
		p := appDir(t, "compose", compose)
		yoho := "app: shop\nservers:\n  primary:\n    ssh: yoho@203.0.113.10\n  edge:\n    ssh: yoho@203.0.113.11\ndestinations:\n  production:\n    servers: [primary]\nbuilder:\n  location: remote\n  remote: build@203.0.113.20\n  platforms: [linux/amd64]\n" + extra
		if err := os.WriteFile(p, []byte(yoho), 0o644); err != nil {
			t.Fatal(err)
		}
		return p
	}
	serverOut := func(c remote.Cmd) (string, error) {
		if strings.Contains(c.Script, "docker version") {
			return "linux/amd64\n", nil
		}
		return "", nil
	}
	hosts := func() []plan.NamedHost {
		return []plan.NamedHost{
			{Name: "primary", Host: &doctorFakeHost{name: "primary", out: serverOut}},
			{Name: "edge", Host: &doctorFakeHost{name: "edge", out: serverOut}},
		}
	}
	run := func(t *testing.T, compose, extra string, opts doctorOptions) (string, error) {
		t.Helper()
		g := &globals{configPath: write(t, compose, extra), json: true}
		cmd := doctorCmd(g)
		var buf bytes.Buffer
		cmd.SetOut(&buf)
		cmd.SetErr(&buf)
		cmd.SetContext(context.Background())
		err := runDoctor(cmd, g, opts)
		return buf.String(), err
	}
	builderHost := func() remote.Host {
		return &doctorFakeHost{name: "builder", out: func(c remote.Cmd) (string, error) {
			if strings.Contains(c.Script, "{{.OSType}}/{{.Architecture}}") {
				return "linux/amd64\n", nil
			}
			return "", fmt.Errorf("unexpected builder command: %s", c.Script)
		}}
	}
	findings := func(t *testing.T, out string) []map[string]any {
		t.Helper()
		var got []map[string]any
		for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
			if line == "" {
				continue
			}
			var ev map[string]any
			if err := json.Unmarshal([]byte(line), &ev); err != nil {
				t.Fatalf("invalid NDJSON %q: %v", line, err)
			}
			if ev["event"] == "finding" {
				got = append(got, ev)
			}
		}
		return got
	}

	t.Run("connect failure is one finding", func(t *testing.T) {
		connects := 0
		out, err := run(t, withBuild, "  direct: auto\n", doctorOptions{
			connect: func(context.Context, *app) ([]plan.NamedHost, func(), error) {
				return hosts(), func() {}, nil
			},
			connectBuilder: func(context.Context, *app) (remote.Host, func(), error) {
				connects++
				return nil, nil, errors.New("no route")
			},
			directProbe: func(context.Context, remote.Host, remote.Host) error {
				t.Fatal("probe ran after builder connect failure")
				return nil
			},
			localExec: func(context.Context, transport.Command) error { return errors.New("no docker") },
		})
		if exitCodeOf(err) != 1 {
			t.Fatalf("auto connect failure should error, exit %d\n%s", exitCodeOf(err), out)
		}
		if connects != 1 {
			t.Fatalf("connectBuilder calls %d", connects)
		}
		var builder []map[string]any
		for _, f := range findings(t, out) {
			if f["subject"] == "builder" {
				builder = append(builder, f)
			}
		}
		if len(builder) != 1 || builder[0]["severity"] != severityError || builder[0]["check"] != "transport" ||
			!strings.Contains(builder[0]["message"].(string), "build@203.0.113.20") || !strings.Contains(builder[0]["message"].(string), "no route") ||
			!strings.Contains(builder[0]["hint"].(string), "ssh build@203.0.113.20") || !strings.Contains(builder[0]["hint"].(string), "yoho builder check") {
			t.Fatalf("builder findings %+v", builder)
		}
	})

	t.Run("required direct ship connect failure is an error", func(t *testing.T) {
		out, err := run(t, withBuild, "  direct: true\n", doctorOptions{
			connect: func(context.Context, *app) ([]plan.NamedHost, func(), error) {
				return hosts(), func() {}, nil
			},
			connectBuilder: func(context.Context, *app) (remote.Host, func(), error) {
				return nil, nil, errors.New("no route")
			},
			localExec: func(context.Context, transport.Command) error { return errors.New("no docker") },
		})
		if exitCodeOf(err) != 1 {
			t.Fatalf("want exit 1, got %v\n%s", err, out)
		}
		n := 0
		for _, f := range findings(t, out) {
			if f["subject"] == "builder" {
				n++
				if f["severity"] != severityError {
					t.Fatalf("got %+v", f)
				}
			}
		}
		if n != 1 {
			t.Fatalf("builder findings %d\n%s", n, out)
		}
	})

	t.Run("direct off never connects or probes", func(t *testing.T) {
		out, err := run(t, imageOnly, "  direct: false\n", doctorOptions{
			connect: func(context.Context, *app) ([]plan.NamedHost, func(), error) {
				return hosts(), func() {}, nil
			},
			connectBuilder: func(context.Context, *app) (remote.Host, func(), error) {
				t.Fatal("connected to builder when no Service builds")
				return nil, nil, nil
			},
			directProbe: func(context.Context, remote.Host, remote.Host) error {
				t.Fatal("probed with direct off")
				return nil
			},
			localExec: func(context.Context, transport.Command) error { return errors.New("no docker") },
		})
		if err != nil {
			t.Fatalf("%v\n%s", err, out)
		}
		var relayed int
		for _, f := range findings(t, out) {
			if f["check"] == "transport" {
				msg, _ := f["message"].(string)
				if strings.Contains(msg, "relayed through local machine") {
					relayed++
				} else {
					t.Fatalf("unexpected transport finding %+v", f)
				}
			}
		}
		if relayed != 2 {
			t.Fatalf("relayed findings %d\n%s", relayed, out)
		}
	})

	t.Run("probe failure is one finding per server", func(t *testing.T) {
		connects, probes := 0, 0
		out, err := run(t, withBuild, "  direct: auto\n", doctorOptions{
			connect: func(context.Context, *app) ([]plan.NamedHost, func(), error) {
				return hosts(), func() {}, nil
			},
			connectBuilder: func(context.Context, *app) (remote.Host, func(), error) {
				connects++
				return builderHost(), func() {}, nil
			},
			directProbe: func(_ context.Context, src, dst remote.Host) error {
				probes++
				if src.Name() != "builder" {
					t.Fatalf("src %s", src.Name())
				}
				return fmt.Errorf("cannot reach %s", dst.Name())
			},
			localExec: func(context.Context, transport.Command) error { return errors.New("no docker") },
		})
		if err != nil {
			t.Fatalf("auto probe failure should warn, %v\n%s", err, out)
		}
		if connects != 1 || probes != 2 {
			t.Fatalf("connects %d probes %d", connects, probes)
		}
		var failed, modes int
		for _, f := range findings(t, out) {
			if f["check"] != "transport" {
				continue
			}
			msg, _ := f["message"].(string)
			if f["severity"] == severityInfo && strings.Contains(msg, "direct ship auto") && !strings.Contains(msg, "probe ok") {
				modes++
				continue
			}
			if f["severity"] != severityWarning || !strings.Contains(msg, "deploys ship every Server's images through this machine") || !strings.Contains(fmt.Sprint(f["hint"]), "yoho builder check") {
				t.Fatalf("finding %+v", f)
			}
			failed++
		}
		if failed != 2 || modes != 2 {
			t.Fatalf("probe findings %d mode findings %d\n%s", failed, modes, out)
		}
	})

	t.Run("direct off connect failure is an error", func(t *testing.T) {
		connects := 0
		out, err := run(t, withBuild, "  direct: false\n", doctorOptions{
			connect: func(context.Context, *app) ([]plan.NamedHost, func(), error) {
				return hosts(), func() {}, nil
			},
			connectBuilder: func(context.Context, *app) (remote.Host, func(), error) {
				connects++
				return nil, nil, errors.New("no route")
			},
			directProbe: func(context.Context, remote.Host, remote.Host) error {
				t.Fatal("probed with direct off")
				return nil
			},
			localExec: func(context.Context, transport.Command) error { return errors.New("no docker") },
		})
		if exitCodeOf(err) != 1 || connects != 1 {
			t.Fatalf("exit %v connects %d\n%s", err, connects, out)
		}
		n := 0
		for _, f := range findings(t, out) {
			if f["subject"] == "builder" {
				n++
				if f["severity"] != severityError || !strings.Contains(fmt.Sprint(f["message"]), "no route") {
					t.Fatalf("%+v", f)
				}
			}
		}
		if n != 1 {
			t.Fatalf("builder findings %d\n%s", n, out)
		}
	})

	t.Run("direct off does not probe after connecting", func(t *testing.T) {
		connects := 0
		out, err := run(t, withBuild, "  direct: false\n", doctorOptions{
			connect: func(context.Context, *app) ([]plan.NamedHost, func(), error) {
				return hosts(), func() {}, nil
			},
			connectBuilder: func(context.Context, *app) (remote.Host, func(), error) {
				connects++
				return &doctorFakeHost{name: "builder", out: func(remote.Cmd) (string, error) {
					t.Fatal("direct off read the Builder")
					return "", nil
				}}, func() {}, nil
			},
			directProbe: func(context.Context, remote.Host, remote.Host) error {
				t.Fatal("probed with direct off")
				return nil
			},
			localExec: func(context.Context, transport.Command) error { return errors.New("no docker") },
		})
		if err != nil || connects != 1 {
			t.Fatalf("exit %v connects %d\n%s", err, connects, out)
		}
		for _, f := range findings(t, out) {
			if f["subject"] == "builder" {
				t.Fatalf("unexpected builder finding %+v", f)
			}
		}
	})

	for _, tc := range []struct {
		name, extra, sev, msg string
	}{
		{"registry auto", "  direct: auto\ntransport:\n  mode: registry\nregistry:\n  server: registry.example\n", severityInfo, "direct ship off: transport.mode registry; images ship through this machine"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			probes := 0
			out, err := run(t, withBuild, tc.extra, doctorOptions{
				connect: func(context.Context, *app) ([]plan.NamedHost, func(), error) {
					return hosts(), func() {}, nil
				},
				connectBuilder: func(context.Context, *app) (remote.Host, func(), error) {
					return builderHost(), func() {}, nil
				},
				directProbe: func(context.Context, remote.Host, remote.Host) error {
					probes++
					return nil
				},
				localExec: func(context.Context, transport.Command) error { return errors.New("no docker") },
			})
			if probes != 0 {
				t.Fatalf("probe calls %d\n%s", probes, out)
			}
			if tc.sev == severityError && exitCodeOf(err) != 1 || tc.sev == severityInfo && err != nil {
				t.Fatalf("exit %v\n%s", err, out)
			}
			n := 0
			for _, f := range findings(t, out) {
				if f["subject"] != "builder" {
					continue
				}
				n++
				if f["severity"] != tc.sev || f["message"] != tc.msg {
					t.Fatalf("%+v", f)
				}
			}
			if n != 1 {
				t.Fatalf("builder findings %d\n%s", n, out)
			}
		})
	}
}

func TestDoctorDirectTrueRegistryDoesNotProbe(t *testing.T) {
	// config.Validate rejects this combination, so runDoctor never reaches
	// the transport check. doctorBuilderShip still has to match deploy.
	a := makeDoctorApp(t, "services:\n  web:\n    build: .\n", func(c *config.Config) {
		c.Builder.Location = "remote"
		c.Builder.Remote = "build@203.0.113.20"
		c.Builder.Direct = config.DirectOn
		c.Builder.Platforms = []string{"linux/amd64"}
		c.Transport.Mode = "registry"
	})
	probes := 0
	ship := directShip{}
	opts := doctorOptions{
		connectBuilder: func(context.Context, *app) (remote.Host, func(), error) {
			return &doctorFakeHost{name: "builder", out: func(remote.Cmd) (string, error) {
				t.Fatal("registry mode read the Builder")
				return "", nil
			}}, func() {}, nil
		},
		directProbe: func(context.Context, remote.Host, remote.Host) error {
			probes++
			return nil
		},
	}
	ship.probe = opts.directProbe
	_, fs := doctorBuilderShip(context.Background(), a, "linux/amd64", true, nil, opts, &ship)
	if probes != 0 || ship.builder != nil || ship.precondition != "transport.mode registry" {
		t.Fatalf("probes %d precondition %q builder %v", probes, ship.precondition, ship.builder)
	}
	if len(fs) != 1 || fs[0].Severity != severityError || fs[0].Subject != "builder" || fs[0].Message != "builder.direct is true but transport.mode registry" || fs[0].Hint != "run yoho builder check, or set builder.direct: auto" {
		t.Fatalf("%+v", fs)
	}
}

func TestDoctorBuildPlatformError(t *testing.T) {
	oldRoot := release.Root
	t.Cleanup(func() { release.Root = oldRoot })
	compose := "services:\n  web:\n    build: .\n"
	for _, remoteBuilder := range []bool{false, true} {
		t.Run(fmt.Sprintf("remote=%v", remoteBuilder), func(t *testing.T) {
			p := appDir(t, "compose", compose)
			if remoteBuilder {
				yoho := "app: shop\nservers:\n  primary:\n    ssh: yoho@203.0.113.10\ndestinations:\n  production:\n    servers: [primary]\nbuilder:\n  location: remote\n  remote: build@203.0.113.20\n  direct: auto\n"
				if err := os.WriteFile(p, []byte(yoho), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			connects, probes := 0, 0
			g := &globals{configPath: p, json: true}
			cmd := doctorCmd(g)
			var buf bytes.Buffer
			cmd.SetOut(&buf)
			cmd.SetErr(&buf)
			cmd.SetContext(context.Background())
			err := runDoctor(cmd, g, doctorOptions{
				connect: func(context.Context, *app) ([]plan.NamedHost, func(), error) {
					h := &doctorFakeHost{name: "primary", out: func(c remote.Cmd) (string, error) {
						if strings.Contains(c.Script, "docker version") {
							return "", errors.New("docker down")
						}
						return "", nil
					}}
					return []plan.NamedHost{{Name: "primary", Host: h}}, func() {}, nil
				},
				connectBuilder: func(context.Context, *app) (remote.Host, func(), error) {
					connects++
					if !remoteBuilder {
						t.Fatal("local build connected to a Builder")
					}
					return &doctorFakeHost{name: "builder"}, func() {}, nil
				},
				directProbe: func(context.Context, remote.Host, remote.Host) error {
					probes++
					return nil
				},
				localExec: func(context.Context, transport.Command) error { return errors.New("no docker") },
			})
			out := buf.String()
			if exitCodeOf(err) != 1 || probes != 0 {
				t.Fatalf("exit %v probes %d\n%s", err, probes, out)
			}
			if remoteBuilder && connects != 1 || !remoteBuilder && connects != 0 {
				t.Fatalf("connects %d", connects)
			}
			n := 0
			for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
				var ev map[string]any
				if json.Unmarshal([]byte(line), &ev) != nil || ev["event"] != "finding" || ev["subject"] != "builder" {
					continue
				}
				n++
				msg, _ := ev["message"].(string)
				if ev["check"] != "transport" || ev["severity"] != severityError || !strings.HasPrefix(msg, "cannot choose a build platform: ") || ev["hint"] != "use one architecture per Destination, or fix builder.platforms" {
					t.Fatalf("%+v", ev)
				}
			}
			if n != 1 {
				t.Fatalf("builder findings %d\n%s", n, out)
			}
		})
	}
}
