package setup

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"

	"github.com/yoho-build/yoho/internal/config"
	"github.com/yoho-build/yoho/internal/remote"
)

type fakeHost struct {
	cmds    []remote.Cmd
	files   map[string][]byte
	respond func(script string) string
}

func (f *fakeHost) Name() string { return "fake" }
func (f *fakeHost) Run(ctx context.Context, c remote.Cmd) error {
	_, err := f.Output(ctx, c)
	return err
}
func (f *fakeHost) Output(_ context.Context, c remote.Cmd) (string, error) {
	f.cmds = append(f.cmds, c)
	if f.respond != nil {
		return f.respond(c.Script), nil
	}
	return "", nil
}
func (f *fakeHost) WriteFile(_ context.Context, p string, data []byte, _ os.FileMode, _ bool) error {
	f.files[p] = data
	return nil
}
func (f *fakeHost) ReadFile(_ context.Context, p string, _ bool) ([]byte, error) {
	if b, ok := f.files[p]; ok {
		return b, nil
	}
	return nil, os.ErrNotExist
}
func (f *fakeHost) Close() error { return nil }

const ubuntu = `PRETTY_NAME="Ubuntu 22.04.5 LTS"
NAME="Ubuntu"
VERSION_ID="22.04"
VERSION_CODENAME=jammy
ID=ubuntu
ID_LIKE=debian
UBUNTU_CODENAME=jammy
`

func host(osRelease, priv string) *fakeHost {
	return &fakeHost{
		files: map[string][]byte{"/etc/os-release": []byte(osRelease)},
		respond: func(s string) string {
			switch {
			case strings.Contains(s, "sudo -n true"):
				return priv
			case strings.HasPrefix(s, "sshd -T"):
				return "port 2222\naddressfamily any"
			case strings.HasPrefix(s, "command -v docker"):
				return "docker not installed"
			case strings.HasPrefix(s, "ufw status"):
				return "Status: active\n\nTo Action From\n2222/tcp ALLOW Anywhere\n80/tcp ALLOW Anywhere"
			case strings.HasPrefix(s, "id -u 'yoho'"):
				return "create user yoho"
			case strings.HasPrefix(s, "for d in"):
				return "create /var/lib/yoho"
			case strings.HasPrefix(s, "timedatectl"):
				return "Etc/UTC"
			}
			return ""
		},
	}
}

func TestParseOSRelease(t *testing.T) {
	o := ParseOSRelease([]byte(ubuntu))
	if o.ID != "ubuntu" || o.Codename != "jammy" || o.PrettyName != "Ubuntu 22.04.5 LTS" {
		t.Fatalf("%+v", o)
	}
}

func TestPlanRefusesNonDebian(t *testing.T) {
	h := host("ID=fedora\nPRETTY_NAME=\"Fedora Linux 40\"\nVERSION_ID=40\n", "root")
	_, err := Plan(context.Background(), h, Config{})
	if err == nil || !strings.Contains(err.Error(), "Debian and Ubuntu only") || !strings.Contains(err.Error(), "Fedora Linux 40") {
		t.Fatalf("err = %v", err)
	}
}

func TestPlanAsRoot(t *testing.T) {
	h := host(ubuntu, "root")
	fw := true
	plan, err := Plan(context.Background(), h, Config{
		Setup:          config.SetupConfig{Firewall: &fw, AllowPorts: []int{8443}, Timezone: "Etc/UTC", Swap: "2G"},
		ProxyPorts:     []int{80, 443},
		AuthorizedKeys: []string{"ssh-ed25519 AAAAC3Nz op@laptop"},
	})
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]PlannedStep{}
	var ids []string
	for _, p := range plan {
		got[p.Step.ID] = p
		ids = append(ids, p.Step.ID)
	}
	if strings.Join(ids, ",") != "docker,user,linger,dirs,firewall,auto-updates,swap,timezone,containerd-image-store" {
		t.Fatalf("steps %v", ids)
	}
	if !got["docker"].Needed || got["docker"].Blocked != "" {
		t.Fatalf("docker %+v", got["docker"])
	}
	fwp := got["firewall"]
	if !fwp.Needed || !strings.Contains(fwp.Detail, "allow 443/tcp") || !strings.Contains(fwp.Detail, "allow 8443/tcp") ||
		strings.Contains(fwp.Detail, "allow 2222/tcp") || strings.Contains(fwp.Detail, "enable ufw") {
		t.Fatalf("firewall %+v", fwp)
	}
	if !strings.Contains(fwp.Step.Title, "2222/tcp") {
		t.Fatalf("detected SSH port missing: %s", fwp.Step.Title)
	}
	sawStatus := false
	for _, c := range h.cmds {
		if strings.HasPrefix(c.Script, "ufw status") {
			sawStatus = true
			if !strings.Contains(c.Script, "/usr/sbin/ufw") || !strings.Contains(c.Script, "/sbin/ufw") {
				t.Fatalf("privileged ufw lookup: %s", c.Script)
			}
		}
	}
	if !sawStatus {
		t.Fatal("root plan did not run ufw status")
	}
	if got["timezone"].Needed {
		t.Fatal("timezone already set")
	}

	// Apply with a confirm that declines swap.
	h.cmds = nil
	var out bytes.Buffer
	err = Apply(context.Background(), h, plan, func(p PlannedStep) bool { return p.Step.ID != "swap" }, &out)
	if err != nil {
		t.Fatal(err)
	}
	var all strings.Builder
	for _, c := range h.cmds {
		if !c.Sudo {
			t.Fatalf("apply without sudo: %s", c.Script)
		}
		all.WriteString(c.Script)
		if out, err := exec.Command("sh", "-n", "-c", c.Script).CombinedOutput(); err != nil {
			t.Errorf("sh -n: %v %s\n%s", err, out, c.Script)
		}
	}
	s := all.String()
	for _, want := range []string{"docker-compose-plugin", "https://download.docker.com/linux/ubuntu jammy stable", "useradd -m -s /bin/bash 'yoho'",
		"ssh-ed25519 AAAAC3Nz op@laptop", "ufw allow 2222/tcp", "ufw --force enable", "/var/lib/yoho/backups"} {
		if !strings.Contains(s, want) {
			t.Errorf("apply missing %q", want)
		}
	}
	if strings.Contains(s, "fallocate") || !strings.Contains(out.String(), "skip Swap") {
		t.Fatal("declined step applied")
	}
	if strings.Index(s, "ufw allow 22") > strings.Index(s, "ufw --force enable") {
		t.Fatal("must allow SSH before enabling ufw")
	}
}

func TestPlanWithoutSudoIsBlocked(t *testing.T) {
	h := host(ubuntu, "none")
	plan, err := Plan(context.Background(), h, Config{})
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range plan {
		if p.Needed && !strings.Contains(p.Blocked, "needs sudo") {
			t.Fatalf("%s needed but not blocked: %+v", p.Step.ID, p)
		}
	}
	h.cmds = nil
	err = Apply(context.Background(), h, plan, func(PlannedStep) bool { return true }, nil)
	if err == nil || !strings.Contains(err.Error(), "need sudo") {
		t.Fatalf("err = %v", err)
	}
	if len(h.cmds) != 0 {
		t.Fatal("blocked steps must not run")
	}
}

func TestFirewallWithoutPrivileges(t *testing.T) {
	const confYes = "# Set to yes to start on boot. Eg: 'ufw allow 22/tcp'\n# ENABLED=no\nENABLED=yes\nLOGLEVEL=low\n"
	cases := []struct {
		name       string
		locate     string
		conf       string
		wantNeeded bool
		detail     string
	}{
		{name: "not installed", locate: "missing", wantNeeded: true, detail: "ufw not installed"},
		{name: "disabled", locate: "found", conf: "ENABLED=no\n", wantNeeded: true, detail: "ufw installed but disabled"},
		{name: "enabled", locate: "found", conf: confYes, wantNeeded: false, detail: "enabled (rules not verified without sudo)"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := host(ubuntu, "none")
			orig := h.respond
			h.respond = func(s string) string {
				if strings.Contains(s, "/usr/sbin/ufw") && strings.Contains(s, "echo found") {
					return tc.locate
				}
				return orig(s)
			}
			if tc.conf != "" {
				h.files["/etc/ufw/ufw.conf"] = []byte(tc.conf)
			}
			plan, err := Plan(context.Background(), h, Config{})
			if err != nil {
				t.Fatal(err)
			}
			var fw PlannedStep
			found := false
			for _, p := range plan {
				if p.Step.ID == "firewall" {
					fw = p
					found = true
				}
			}
			if !found {
				t.Fatal("no firewall step")
			}
			if fw.Needed != tc.wantNeeded || fw.Detail != tc.detail {
				t.Fatalf("needed=%v detail=%q blocked=%q", fw.Needed, fw.Detail, fw.Blocked)
			}
			if tc.wantNeeded && !strings.Contains(fw.Blocked, "needs sudo") {
				t.Fatalf("blocked %q", fw.Blocked)
			}
			if !tc.wantNeeded && fw.Blocked != "" {
				t.Fatalf("enabled firewall blocked the run: %q", fw.Blocked)
			}
			sawLocate := false
			for _, c := range h.cmds {
				if strings.Contains(c.Script, "ufw status") {
					t.Fatalf("unprivileged plan ran ufw status: %s", c.Script)
				}
				if strings.Contains(c.Script, "echo found") {
					sawLocate = true
					if !strings.Contains(c.Script, "/usr/sbin/ufw") || !strings.Contains(c.Script, "/sbin/ufw") {
						t.Fatalf("locate script: %s", c.Script)
					}
				}
			}
			if !sawLocate {
				t.Fatal("did not look for /usr/sbin/ufw or /sbin/ufw")
			}
			h.cmds = nil
			err = Apply(context.Background(), h, plan, func(PlannedStep) bool { return true }, nil)
			if err == nil || !strings.Contains(err.Error(), "need sudo") {
				t.Fatalf("err = %v", err)
			}
			if strings.Contains(err.Error(), "firewall") != tc.wantNeeded {
				t.Fatalf("err = %v", err)
			}
			if len(h.cmds) != 0 {
				t.Fatal("blocked steps must not run")
			}
		})
	}
}

func TestPlanSudoAvailableButNotConfigured(t *testing.T) {
	h := host(ubuntu, "sudo")
	plan, err := Plan(context.Background(), h, Config{Sudo: false})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(plan[0].Blocked, "sudo: true") {
		t.Fatalf("%+v", plan[0])
	}
}

func TestMergeContainerdSnapshotter(t *testing.T) {
	cur := map[string]any{"log-driver": "local", "features": map[string]any{"buildkit": true}}
	b, err := MergeContainerdSnapshotter(cur)
	if err != nil {
		t.Fatal(err)
	}
	var back map[string]any
	if err := json.Unmarshal(b, &back); err != nil {
		t.Fatal(err)
	}
	f := back["features"].(map[string]any)
	if back["log-driver"] != "local" || f["buildkit"] != true || f["containerd-snapshotter"] != true {
		t.Fatalf("%s", b)
	}
	if _, err := MergeContainerdSnapshotter(map[string]any{"features": "x"}); err == nil {
		t.Fatal("non-object features accepted")
	}
}

func TestInvalidInputsRejected(t *testing.T) {
	for _, c := range []Config{
		{Setup: config.SetupConfig{User: "Bad User"}},
		{Setup: config.SetupConfig{Swap: "2G; rm -rf /"}},
		{Setup: config.SetupConfig{Packages: []string{"vim;reboot"}}},
		{AuthorizedKeys: []string{"ssh-ed25519 AAA\nevil"}},
	} {
		if _, err := Plan(context.Background(), host(ubuntu, "root"), c); err == nil {
			t.Errorf("accepted %+v", c)
		}
	}
}

func TestApplySkipsDependentOfDeclinedStep(t *testing.T) {
	h := host(ubuntu, "root")
	plan, err := Plan(context.Background(), h, Config{AuthorizedKeys: []string{"ssh-ed25519 AAAAC3Nz op@laptop"}})
	if err != nil {
		t.Fatal(err)
	}
	h.cmds = nil
	var asked []string
	var out bytes.Buffer
	err = Apply(context.Background(), h, plan, func(p PlannedStep) bool {
		asked = append(asked, p.Step.ID)
		return p.Step.ID != "user"
	}, &out)
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range asked {
		if id == "dirs" {
			t.Fatalf("prompted for dirs after declined user: %v", asked)
		}
	}
	if !strings.Contains(out.String(), "skip Yoho directories under /var/lib/yoho (owner yoho, 0700): needs Deploy user yoho") {
		t.Fatalf("output:\n%s", out.String())
	}
	for _, c := range h.cmds {
		if strings.Contains(c.Script, "install -d") || strings.Contains(c.Script, "useradd") {
			t.Fatalf("ran skipped step: %s", c.Script)
		}
	}
}

func TestApplyAllRunsUserBeforeDirs(t *testing.T) {
	h := host(ubuntu, "root")
	plan, err := Plan(context.Background(), h, Config{AuthorizedKeys: []string{"ssh-ed25519 AAAAC3Nz op@laptop"}})
	if err != nil {
		t.Fatal(err)
	}
	h.cmds = nil
	if err := Apply(context.Background(), h, plan, func(PlannedStep) bool { return true }, nil); err != nil {
		t.Fatal(err)
	}
	u, d := -1, -1
	for i, c := range h.cmds {
		if strings.Contains(c.Script, "useradd") {
			u = i
		}
		if strings.Contains(c.Script, "install -d -m 0700 -o 'yoho'") {
			d = i
		}
	}
	if u < 0 || d < 0 || u > d {
		t.Fatalf("user at %d, dirs at %d", u, d)
	}
}

func TestPlanInstallsRsyncForServerBuilder(t *testing.T) {
	h := host(ubuntu, "root")
	base := h.respond
	missing := true
	h.respond = func(s string) string {
		if strings.HasPrefix(s, "for p in") {
			if missing {
				return "install rsync"
			}
			return ""
		}
		return base(s)
	}
	cfg := Config{Setup: config.SetupConfig{Packages: []string{"htop"}}, BuildOnServer: true}
	find := func() PlannedStep {
		plan, err := Plan(context.Background(), h, cfg)
		if err != nil {
			t.Fatal(err)
		}
		for _, p := range plan {
			if p.Step.ID == "packages" {
				return p
			}
		}
		t.Fatal("no packages step")
		return PlannedStep{}
	}
	p := find()
	if !p.Needed || p.Detail != "install rsync" || p.Step.Title != "Extra packages: htop rsync" {
		t.Fatalf("%+v", p)
	}
	missing = false
	if p := find(); p.Needed || p.Detail != "ok" {
		t.Fatalf("rsync present: %+v", p)
	}

	// Without the server builder there is no packages step; no duplicate when listed.
	plan, err := Plan(context.Background(), h, Config{})
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range plan {
		if p.Step.ID == "packages" {
			t.Fatal("unexpected packages step")
		}
	}
	cfg.Setup.Packages = []string{"rsync"}
	if p := find(); p.Step.Title != "Extra packages: rsync" {
		t.Fatalf("dup: %s", p.Step.Title)
	}
}

func lingerHost(state string) *fakeHost {
	h := host(ubuntu, "root")
	prev := h.respond
	h.respond = func(s string) string {
		if strings.Contains(s, "/var/lib/systemd/linger/") {
			return state
		}
		return prev(s)
	}
	return h
}

func lingerPlan(t *testing.T, h *fakeHost) PlannedStep {
	t.Helper()
	plan, err := Plan(context.Background(), h, Config{AuthorizedKeys: []string{"ssh-ed25519 AAAAC3Nz op@laptop"}})
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range plan {
		if p.Step.ID == "linger" {
			return p
		}
	}
	t.Fatal("no linger step")
	return PlannedStep{}
}

func TestLingerStepStates(t *testing.T) {
	for state, want := range map[string]bool{"off": true, "on": false, "n/a": false} {
		h := lingerHost(state)
		p := lingerPlan(t, h)
		if p.Needed != want {
			t.Errorf("%s: needed=%v detail=%q", state, p.Needed, p.Detail)
		}
		if p.Step.Title != "Linger for yoho (Scheduled Jobs run while logged out)" {
			t.Errorf("title %q", p.Step.Title)
		}
		for _, c := range h.cmds {
			if strings.Contains(c.Script, "/var/lib/systemd/linger/'yoho'") || strings.Contains(c.Script, "linger/") {
				if c.Sudo || !strings.Contains(c.Script, "'/var/lib/systemd/linger/yoho'") || strings.Contains(c.Script, "loginctl show-user") {
					t.Errorf("bad inspection: %+v", c)
				}
			}
		}
	}
	if p := lingerPlan(t, lingerHost("n/a")); !strings.Contains(p.Detail, "not applicable") {
		t.Errorf("detail %q", p.Detail)
	}
}

func TestLingerApplyAndDependencySkip(t *testing.T) {
	h := lingerHost("off")
	plan, _ := Plan(context.Background(), h, Config{AuthorizedKeys: []string{"ssh-ed25519 AAAAC3Nz op@laptop"}})
	h.cmds = nil
	if err := Apply(context.Background(), h, plan, func(PlannedStep) bool { return true }, nil); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, c := range h.cmds {
		if strings.Contains(c.Script, "set -eu") && strings.Contains(c.Script, "loginctl enable-linger 'yoho'") && c.Sudo {
			found = true
		}
	}
	if !found {
		t.Fatalf("enable-linger not run: %+v", h.cmds)
	}

	h = lingerHost("off")
	plan, _ = Plan(context.Background(), h, Config{AuthorizedKeys: []string{"ssh-ed25519 AAAAC3Nz op@laptop"}})
	h.cmds = nil
	var out bytes.Buffer
	var asked []string
	if err := Apply(context.Background(), h, plan, func(p PlannedStep) bool {
		asked = append(asked, p.Step.ID)
		return p.Step.ID != "user"
	}, &out); err != nil {
		t.Fatal(err)
	}
	for _, id := range asked {
		if id == "linger" {
			t.Fatalf("prompted for linger after declined user: %v", asked)
		}
	}
	if !strings.Contains(out.String(), "skip Linger for yoho (Scheduled Jobs run while logged out): needs Deploy user yoho") {
		t.Fatalf("output:\n%s", out.String())
	}
	for _, c := range h.cmds {
		if strings.Contains(c.Script, "enable-linger") {
			t.Fatal("ran skipped linger step")
		}
	}
}

// userHost answers the user, linger and directory checks. exists: the deploy
// user exists already; root: it is uid 0 (no docker group line).
func userHost(user string, exists bool) *fakeHost {
	h := host(ubuntu, "root")
	prev := h.respond
	h.respond = func(s string) string {
		switch {
		case strings.HasPrefix(s, "id -u '"+user+"'"):
			if exists {
				return ""
			}
			return "create user " + user
		case strings.Contains(s, "/var/lib/systemd/linger/"):
			return "off"
		}
		return prev(s)
	}
	return h
}

func planByID(t *testing.T, plan []PlannedStep) map[string]PlannedStep {
	t.Helper()
	m := map[string]PlannedStep{}
	for _, p := range plan {
		m[p.Step.ID] = p
	}
	return m
}

func applyDecliningUser(t *testing.T, h *fakeHost, plan []PlannedStep) (string, []string) {
	t.Helper()
	var out bytes.Buffer
	var asked []string
	if err := Apply(context.Background(), h, plan, func(p PlannedStep) bool {
		asked = append(asked, p.Step.ID)
		return p.Step.ID != "user"
	}, &out); err != nil {
		t.Fatal(err)
	}
	return out.String(), asked
}

func TestRootDeployUserNeedsNothingWithoutKeys(t *testing.T) {
	h := userHost("root", true)
	plan, err := Plan(context.Background(), h, Config{Setup: config.SetupConfig{User: "root"}, AuthorizedKeys: []string{}})
	if err != nil {
		t.Fatal(err)
	}
	m := planByID(t, plan)
	if m["user"].Needed {
		t.Fatalf("user step needed: %q", m["user"].Detail)
	}
	if !m["dirs"].Needed || !m["linger"].Needed {
		t.Fatalf("dirs/linger not needed: %+v %+v", m["dirs"], m["linger"])
	}
	var script string
	for _, c := range h.cmds {
		if strings.HasPrefix(c.Script, "id -u 'root'") {
			script = c.Script
		}
	}
	if !strings.Contains(script, `[ "$(id -u 'root' 2>/dev/null)" = 0 ] || { id -nG`) {
		t.Fatalf("docker group check not guarded by uid 0:\n%s", script)
	}
	if strings.Contains(script, "authorize key") {
		t.Fatalf("no keys requested:\n%s", script)
	}
	if err := Apply(context.Background(), h, plan, func(PlannedStep) bool { return true }, nil); err != nil {
		t.Fatal(err)
	}
	for _, c := range h.cmds {
		if strings.Contains(c.Script, "useradd") {
			t.Fatalf("user step ran: %s", c.Script)
		}
	}
}

func TestUserApplyGuardsDockerGroupForUID0(t *testing.T) {
	s := userStep("root", nil)
	h := userHost("root", false)
	if err := s.Apply(context.Background(), h); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(h.cmds[0].Script, `[ "$(id -u 'root' 2>/dev/null)" = 0 ] || usermod -aG docker 'root'`) {
		t.Fatalf("script:\n%s", h.cmds[0].Script)
	}
}

func TestUnsetKeysStillAuthorizeProvided(t *testing.T) {
	h := userHost("yoho", true)
	plan, err := Plan(context.Background(), h, Config{AuthorizedKeys: []string{"ssh-ed25519 AAAAC3Nz op@laptop"}})
	if err != nil {
		t.Fatal(err)
	}
	var script string
	for _, c := range h.cmds {
		if strings.HasPrefix(c.Script, "id -u 'yoho'") {
			script = c.Script
		}
	}
	if !strings.Contains(script, "authorize key op@laptop") {
		t.Fatalf("key check missing:\n%s", script)
	}
	if planByID(t, plan)["user"].Detail == "" {
		t.Fatal("empty detail")
	}
}

func TestDeclinedUserKeepsDependentsWhenUserExists(t *testing.T) {
	h := userHost("yoho", true)
	// An existing user still lacking the docker group makes the step needed.
	prev := h.respond
	h.respond = func(s string) string {
		if strings.HasPrefix(s, "id -u 'yoho'") {
			return "add yoho to docker group (root-equivalent)"
		}
		return prev(s)
	}
	plan, err := Plan(context.Background(), h, Config{AuthorizedKeys: []string{}})
	if err != nil {
		t.Fatal(err)
	}
	if !planByID(t, plan)["user"].Needed {
		t.Fatal("user step not needed")
	}
	h.cmds = nil
	out, asked := applyDecliningUser(t, h, plan)
	if !slices.Contains(asked, "dirs") || !slices.Contains(asked, "linger") {
		t.Fatalf("dirs/linger not offered: %v\n%s", asked, out)
	}
	ran := ""
	for _, c := range h.cmds {
		ran += c.Script
	}
	if !strings.Contains(ran, "enable-linger") || !strings.Contains(ran, "install -d -m 0700 -o 'yoho'") || strings.Contains(ran, "useradd") {
		t.Fatalf("ran:\n%s", ran)
	}
}

func TestDeclinedUserBlocksDependentsWhenUserMissing(t *testing.T) {
	h := userHost("yoho", false)
	plan, err := Plan(context.Background(), h, Config{AuthorizedKeys: []string{}})
	if err != nil {
		t.Fatal(err)
	}
	h.cmds = nil
	out, asked := applyDecliningUser(t, h, plan)
	if slices.Contains(asked, "dirs") || slices.Contains(asked, "linger") {
		t.Fatalf("dependents offered: %v", asked)
	}
	if !strings.Contains(out, "needs Deploy user yoho") {
		t.Fatalf("output:\n%s", out)
	}
}

func TestContainerdDecision(t *testing.T) {
	for _, tc := range []struct {
		name, state                      string
		explicit, disabled, failed, want bool
	}{
		{name: "fresh", state: "absent", want: true},
		{name: "empty", state: "empty", want: true},
		{name: "busy", state: "busy"},
		{name: "unknown", state: ""},
		{name: "probe error", state: "empty", failed: true},
		{name: "explicit busy", state: "busy", explicit: true, want: true},
		{name: "opt out", state: "empty", disabled: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var err error
			if tc.failed {
				err = fmt.Errorf("probe failed")
			}
			got, hint := containerdDecision(tc.explicit, tc.disabled, tc.state, err)
			if got != tc.want || hint == "" {
				t.Fatalf("%v %q", got, hint)
			}
		})
	}
}

func TestAutomaticContainerdRechecksBeforeApply(t *testing.T) {
	h := host(ubuntu, "root")
	h.respond = func(s string) string {
		if strings.Contains(s, "ids=$(docker ps -q)") {
			return "busy"
		}
		return ""
	}
	s := containerdStep(false)
	if err := s.apply(context.Background(), h); err == nil {
		t.Fatal("restarted a busy Server")
	}
	for _, c := range h.cmds {
		if strings.Contains(c.Script, "systemctl restart") {
			t.Fatal("Docker restarted")
		}
	}
	if len(h.files) != 1 {
		t.Fatal("daemon config changed")
	}
}

func TestContainerdPlanOptOut(t *testing.T) {
	h := host(ubuntu, "root")
	steps, err := Plan(context.Background(), h, Config{NoContainerdImageStore: true})
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range steps {
		if s.Step.ID == "containerd-image-store" {
			t.Fatal("opt out ignored")
		}
	}
}

func TestContainerdStepCheck(t *testing.T) {
	for _, tc := range []struct {
		state            string
		explicit, needed bool
	}{
		{state: "absent", needed: true}, {state: "empty", needed: true}, {state: "busy"}, {state: ""}, {state: "busy", explicit: true, needed: true},
	} {
		t.Run(fmt.Sprintf("%s/explicit=%v", tc.state, tc.explicit), func(t *testing.T) {
			h := host(ubuntu, "root")
			h.respond = func(script string) string {
				if strings.Contains(script, "ids=$(docker ps -q)") {
					return tc.state
				}
				return ""
			}
			needed, detail, err := containerdStep(tc.explicit).Check(context.Background(), h)
			if err != nil || needed != tc.needed {
				t.Fatalf("needed=%v detail=%s err=%v", needed, detail, err)
			}
			if !needed && !strings.Contains(detail, "--containerd-image-store") {
				t.Fatal(detail)
			}
		})
	}
}

func TestImageStoreProbeScript(t *testing.T) {
	h := host(ubuntu, "root")
	_, _ = imageStoreServerState(context.Background(), h)
	script := h.cmds[0].Script
	for _, tc := range []struct {
		body, want string
		failed     bool
	}{
		{body: "exit 0", want: "empty"},
		{body: "echo abc", want: "busy"},
		{body: "exit 1", failed: true},
	} {
		t.Run(tc.body, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.WriteFile(dir+"/docker", []byte("#!/bin/sh\n"+tc.body+"\n"), 0o755); err != nil {
				t.Fatal(err)
			}
			cmd := exec.Command("sh", "-c", script)
			cmd.Env = append(os.Environ(), "PATH="+dir+":"+os.Getenv("PATH"))
			out, err := cmd.CombinedOutput()
			if (err != nil) != tc.failed || strings.TrimSpace(string(out)) != tc.want {
				t.Fatalf("%q %v", out, err)
			}
		})
	}
}

func TestContainerdPlanWithoutSudo(t *testing.T) {
	for _, active := range []bool{false, true} {
		for _, explicit := range []bool{false, true} {
			t.Run(fmt.Sprintf("active=%v/explicit=%v", active, explicit), func(t *testing.T) {
				h := host(ubuntu, "none")
				base := h.respond
				h.respond = func(script string) string {
					if active && strings.Contains(script, ".DriverStatus") {
						return `[["driver-type","io.containerd.snapshotter.v1"]]`
					}
					return base(script)
				}
				steps, err := Plan(context.Background(), h, Config{ContainerdImageStore: explicit})
				if err != nil {
					t.Fatal(err)
				}
				var found bool
				for _, p := range steps {
					if p.Step.ID != "containerd-image-store" {
						continue
					}
					found = true
					if active {
						if p.Needed || p.Blocked != "" || p.Detail != "ok" {
							t.Fatalf("%+v", p)
						}
					} else if explicit {
						if !p.Needed || p.Blocked == "" {
							t.Fatalf("%+v", p)
						}
					} else if p.Needed || p.Blocked != "" || !strings.Contains(p.Detail, "--containerd-image-store") {
						t.Fatalf("%+v", p)
					}
				}
				if !found {
					t.Fatal("missing step")
				}
				for _, cmd := range h.cmds {
					if strings.Contains(cmd.Script, "daemon.json") {
						t.Fatalf("read privileged config: %s", cmd.Script)
					}
				}
			})
		}
	}
}

func TestContainerdAlreadyActive(t *testing.T) {
	for _, explicit := range []bool{false, true} {
		h := host(ubuntu, "root")
		h.respond = func(script string) string {
			if strings.Contains(script, ".DriverStatus") {
				return `[["driver-type","io.containerd.snapshotter.v1"]]`
			}
			return ""
		}
		step := containerdStep(explicit)
		needed, detail, err := step.Check(context.Background(), h)
		if err != nil || needed || detail != "ok" {
			t.Fatalf("%v %q %v", needed, detail, err)
		}
		if err := step.apply(context.Background(), h); err != nil {
			t.Fatal(err)
		}
		for _, cmd := range h.cmds {
			if cmd.Sudo || strings.Contains(cmd.Script, "daemon.json") || strings.Contains(cmd.Script, "restart") {
				t.Fatalf("unnecessary mutation or sudo: %+v", cmd)
			}
		}
		if len(h.files) != 1 {
			t.Fatal("config changed")
		}
	}
}

func TestReviewProvisioningCallbackRunsAfterDirectories(t *testing.T) {
	provisioned := false
	recorded := false
	step := &Step{ID: "dirs", apply: func(context.Context, remote.Host) error { provisioned = true; return nil }, OnApplied: func(context.Context) error {
		if !provisioned {
			t.Fatal("operation wrote before privileged directory provisioning")
		}
		recorded = true
		return nil
	}}
	if err := Apply(context.Background(), &fakeHost{}, []PlannedStep{{Step: step, Needed: true}}, func(PlannedStep) bool { return true }, nil); err != nil {
		t.Fatal(err)
	}
	if !recorded {
		t.Fatal("setup did not record operation after provisioning")
	}
	provisioned, recorded = false, false
	if err := Apply(context.Background(), &fakeHost{}, []PlannedStep{{Step: step, Needed: true}}, func(PlannedStep) bool { return false }, nil); err != nil {
		t.Fatal(err)
	}
	if recorded || provisioned {
		t.Fatal("declined provisioning started an operation")
	}
}

func TestDirsStepCheckScript(t *testing.T) {
	step := dirsStep("root")
	var script string
	h := &fakeHost{respond: func(s string) string {
		script = s
		return "chown/chmod /var/lib/yoho (currently yoho 700, want root 700)\n"
	}}
	needed, detail, err := step.check(context.Background(), h)
	if err != nil {
		t.Fatal(err)
	}
	if !needed || !strings.Contains(detail, "currently yoho 700, want root 700") {
		t.Fatalf("needed=%v detail=%q", needed, detail)
	}
	if out, err := exec.Command("sh", "-n", "-c", script).CombinedOutput(); err != nil {
		t.Fatalf("invalid POSIX sh: %v %s\n%s", err, out, script)
	}
}
