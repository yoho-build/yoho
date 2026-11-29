package cli

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"github.com/yoho-build/yoho/internal/config"
	"github.com/yoho-build/yoho/internal/remote"
	"github.com/yoho-build/yoho/internal/setup"
	"github.com/yoho-build/yoho/internal/ui"
)

func TestResolveAuthorizedKeys(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	if err := os.MkdirAll(filepath.Join(home, ".ssh"), 0o700); err != nil {
		t.Fatal(err)
	}
	local := "ssh-ed25519 AAAAC3Nz op@laptop"
	if err := os.WriteFile(filepath.Join(home, ".ssh", "id.pub"), []byte(local+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := resolveAuthorizedKeys(nil); !reflect.DeepEqual(got, []string{local}) {
		t.Errorf("unset: %v", got)
	}
	if got := resolveAuthorizedKeys([]string{}); len(got) != 0 {
		t.Errorf("explicit empty: %v", got)
	}
	if got := resolveAuthorizedKeys([]string{"ssh-rsa X"}); !reflect.DeepEqual(got, []string{"ssh-rsa X"}) {
		t.Errorf("explicit: %v", got)
	}
}

func TestSetupServerRootOwnershipWarning(t *testing.T) {
	for _, tc := range []struct {
		name      string
		ssh       string
		setupUser string
		wantWarn  string
	}{
		{"root with default yoho user", "root@203.0.113.10", "", "yoho@203.0.113.10"},
		{"root with setup.user root", "root@203.0.113.10", "root", ""},
		{"non-root user", "yoho@203.0.113.10", "yoho", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var buf bytes.Buffer
			a := &app{ui: ui.New(&buf, ui.Human, false)}
			cmd := &cobra.Command{}
			cmd.SetContext(context.Background())
			cmd.SetOut(&buf)
			h := &doctorFakeHost{
				files: map[string][]byte{"/etc/os-release": []byte("ID=ubuntu\nVERSION_CODENAME=jammy\nPRETTY_NAME=\"Ubuntu 22.04\"\n")},
				out: func(c remote.Cmd) (string, error) {
					switch {
					case strings.Contains(c.Script, "sudo -n true"):
						return "root\n", nil
					case strings.HasPrefix(c.Script, "sshd -T"):
						return "port 22\n", nil
					case strings.HasPrefix(c.Script, "for d in"):
						return "chown/chmod /var/lib/yoho (currently yoho 700, want root 700)\n", nil
					}
					return "", nil
				},
			}
			err := a.setupServer(cmd, h, "primary", tc.ssh, setup.Config{Setup: config.SetupConfig{User: tc.setupUser}}, true, false)
			if err != nil {
				t.Fatalf("setupServer: %v\n%s", err, buf.String())
			}
			out := buf.String()
			if tc.wantWarn != "" {
				if !strings.Contains(out, tc.wantWarn) {
					t.Fatalf("missing warning with %q:\n%s", tc.wantWarn, out)
				}
			} else if strings.Contains(out, "breaks Backups and audit logs") {
				t.Fatalf("unexpected root ownership warning:\n%s", out)
			}
			if !strings.Contains(out, "different ownership") {
				t.Fatalf("missing existing directory ownership warning:\n%s", out)
			}
		})
	}
}
