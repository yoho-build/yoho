package proxy

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func TestCaddyValidateGoldens(t *testing.T) {
	if os.Getenv("YOHO_E2E") != "1" {
		t.Skip("set YOHO_E2E=1 to validate rendered Caddy JSON with the pinned image")
	}
	if _, err := exec.LookPath("docker"); err != nil {
		t.Skip("docker is not installed")
	}
	dir := filepath.Join("testdata", "caddy")
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	validate := func(t *testing.T, name string, body []byte) {
		t.Helper()
		cmd := exec.Command("docker", "run", "--rm", "-i", DefaultCaddyImage, "sh", "-c", "cat >/tmp/c.json && caddy validate --config /tmp/c.json")
		cmd.Stdin = bytes.NewReader(body)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("%s: %v\n%s", name, err, out)
		}
	}
	for _, e := range entries {
		if e.IsDir() || filepath.Ext(e.Name()) != ".json" {
			continue
		}
		body, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			t.Fatal(err)
		}
		t.Run(e.Name(), func(t *testing.T) { validate(t, e.Name(), body) })
	}
	empty, err := Render(Settings{HTTPPort: 80, HTTPSPort: 443}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Run("empty", func(t *testing.T) { validate(t, "empty", empty) })
}
