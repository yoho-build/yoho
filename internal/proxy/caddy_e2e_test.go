package proxy

import (
	"context"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/yoho-build/yoho/internal/proxy/spec"
)

func TestE2ECaddy(t *testing.T) {
	if os.Getenv("YOHO_E2E") != "1" {
		t.Skip("set YOHO_E2E=1 to run the Caddy Docker end-to-end test")
	}
	if _, err := exec.LookPath("docker"); err != nil {
		t.Skip("docker is not installed")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()
	if out, err := exec.CommandContext(ctx, "docker", "run", "--rm", DefaultCaddyImage, "caddy", "version").CombinedOutput(); err != nil {
		t.Skipf("cannot run %s: %v %s", DefaultCaddyImage, err, out)
	}
	// Checked again on the test network, after it exists.
	arch, err := exec.CommandContext(ctx, "docker", "image", "inspect", DefaultCaddyImage, "--format", "{{.Architecture}}").Output()
	if err != nil {
		t.Fatal(err)
	}
	linuxBin := filepath.Join(t.TempDir(), "e2ehttp-linux")
	build := exec.Command("go", "build", "-o", linuxBin, "./testdata/e2ehttp")
	build.Env = append(os.Environ(), "GOOS=linux", "GOARCH="+strings.TrimSpace(string(arch)), "CGO_ENABLED=0")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("linux backend: %v %s", err, out)
	}
	netName := "yoho-e2e-caddy-net"
	names := []string{"yoho-e2e-caddy-a", "yoho-e2e-caddy-b", "yoho-e2e-caddy-proxy", "yoho-e2e-caddy-kamal"}
	cleanup := func() {
		for _, n := range names {
			_ = exec.Command("docker", "rm", "-f", n).Run()
		}
		_ = exec.Command("docker", "network", "rm", netName).Run()
	}
	cleanup()
	t.Cleanup(cleanup)
	if out, err := exec.CommandContext(ctx, "docker", "network", "create", netName).CombinedOutput(); err != nil {
		t.Fatalf("network: %v %s", err, out)
	}
	if !containerDNS(ctx, netName) {
		t.Skip("container DNS did not resolve; the Caddy E2E needs CI or the QA Server")
	}
	for _, n := range []string{"yoho-e2e-caddy-a", "yoho-e2e-caddy-b"} {
		if out, err := exec.CommandContext(ctx, "docker", "run", "-d", "--name", n, "--network", netName, "--entrypoint", "sleep", DefaultCaddyImage, "3600").CombinedOutput(); err != nil {
			t.Fatalf("backend %s: %v %s", n, err, out)
		}
		if out, err := exec.CommandContext(ctx, "docker", "cp", linuxBin, n+":/e2ehttp").CombinedOutput(); err != nil {
			t.Fatalf("copy backend %s: %v %s", n, err, out)
		}
		_ = exec.CommandContext(ctx, "docker", "exec", n, "chmod", "755", "/e2ehttp").Run()
		if out, err := exec.CommandContext(ctx, "docker", "exec", "-d", n, "/e2ehttp").CombinedOutput(); err != nil {
			t.Fatalf("start backend %s: %v %s", n, err, out)
		}
	}
	cfgDir := t.TempDir()
	var cfgPath string
	write := func(routes []RouteSpec) {
		t.Helper()
		body, err := Render(Settings{HTTPPort: 80, HTTPSPort: 0}, routes)
		if err != nil {
			t.Fatal(err)
		}
		cfgPath = filepath.Join(cfgDir, "caddy.json")
		if err := os.WriteFile(cfgPath, body, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	route := func(target string) RouteSpec {
		return RouteSpec{Name: "web", Targets: []string{target}, Options: spec.Options{Hosts: []string{"app.test"}}}
	}
	write([]RouteSpec{route("yoho-e2e-caddy-a:8080")})
	port := freePort(t)
	runCaddy := func() {
		t.Helper()
		if out, err := exec.CommandContext(ctx, "docker", "create", "--name", "yoho-e2e-caddy-proxy", "--network", netName,
			"-p", fmt.Sprintf("127.0.0.1:%d:80", port), DefaultCaddyImage, "caddy", "run", "--config", "/caddy.json").CombinedOutput(); err != nil {
			t.Fatalf("caddy create: %v %s", err, out)
		}
		if out, err := exec.CommandContext(ctx, "docker", "cp", cfgPath, "yoho-e2e-caddy-proxy:/caddy.json").CombinedOutput(); err != nil {
			t.Fatalf("caddy config: %v %s", err, out)
		}
		if out, err := exec.CommandContext(ctx, "docker", "start", "yoho-e2e-caddy-proxy").CombinedOutput(); err != nil {
			t.Fatalf("caddy start: %v %s", err, out)
		}
	}
	push := func() {
		t.Helper()
		if out, err := exec.CommandContext(ctx, "docker", "cp", cfgPath, "yoho-e2e-caddy-proxy:/caddy.json").CombinedOutput(); err != nil {
			t.Fatalf("caddy config: %v %s", err, out)
		}
		if out, err := exec.CommandContext(ctx, "docker", "exec", "yoho-e2e-caddy-proxy", "caddy", "reload", "--config", "/caddy.json", "--address", "localhost:2019").CombinedOutput(); err != nil {
			t.Fatalf("reload: %v %s", err, out)
		}
	}
	runCaddy()
	if err := waitHTTP(t, port, "app.test", 200); err != nil {
		t.Fatal(err)
	}
	if code := curlCode(t, port, "no.test"); code != 404 {
		t.Fatalf("unknown host %d", code)
	}
	slow := make(chan int, 1)
	go func() { slow <- curlPath(t, port, "app.test", "/slow") }()
	time.Sleep(200 * time.Millisecond)
	write([]RouteSpec{route("yoho-e2e-caddy-b:8080")})
	push()
	if code := <-slow; code != 200 {
		t.Fatalf("spanning request %d", code)
	}
	if out, err := exec.CommandContext(ctx, "docker", "rm", "-f", "yoho-e2e-caddy-a").CombinedOutput(); err != nil {
		t.Fatalf("stop old backend: %v %s", err, out)
	}
	if err := waitHTTP(t, port, "app.test", 200); err != nil {
		t.Fatal(err)
	}
	write(nil)
	push()
	if code := curlCode(t, port, "app.test"); code != 404 {
		t.Fatalf("removed route %d", code)
	}
	if out, err := exec.CommandContext(ctx, "docker", "rm", "-f", "yoho-e2e-caddy-proxy").CombinedOutput(); err != nil {
		t.Fatalf("stop caddy: %v %s", err, out)
	}
	if out, err := exec.CommandContext(ctx, "docker", "run", "-d", "--name", "yoho-e2e-caddy-kamal", "--network", netName,
		"-p", fmt.Sprintf("127.0.0.1:%d:80", port), DefaultImage).CombinedOutput(); err != nil {
		t.Skipf("kamal-proxy image is not runnable here: %v %s", err, out)
	}
	if out, err := exec.CommandContext(ctx, "docker", "exec", "yoho-e2e-caddy-kamal", "kamal-proxy", "deploy", "web",
		"--target", "yoho-e2e-caddy-b:8080", "--host", "app.test", "--health-check-path", "/up").CombinedOutput(); err != nil {
		t.Fatalf("kamal deploy: %v %s", err, out)
	}
	if err := waitHTTP(t, port, "app.test", 200); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.CommandContext(ctx, "docker", "rm", "-f", "yoho-e2e-caddy-kamal").CombinedOutput(); err != nil {
		t.Fatalf("stop kamal: %v %s", err, out)
	}
	write([]RouteSpec{route("yoho-e2e-caddy-b:8080")})
	runCaddy()
	if err := waitHTTP(t, port, "app.test", 200); err != nil {
		t.Fatal(err)
	}
}

func containerDNS(ctx context.Context, network string) bool {
	_ = exec.Command("docker", "rm", "-f", "yoho-e2e-caddy-dns").Run()
	if err := exec.CommandContext(ctx, "docker", "run", "-d", "--name", "yoho-e2e-caddy-dns", "--network", network, "--entrypoint", "sleep", DefaultCaddyImage, "30").Run(); err != nil {
		return false
	}
	defer exec.Command("docker", "rm", "-f", "yoho-e2e-caddy-dns").Run()
	out, _ := exec.CommandContext(ctx, "docker", "run", "--rm", "--network", network, DefaultCaddyImage, "wget", "-q", "-T", "3", "-O", "-", "http://yoho-e2e-caddy-dns:9/").CombinedOutput()
	text := strings.ToLower(string(out))
	return !strings.Contains(text, "bad address") && !strings.Contains(text, "could not resolve")
}

func freePort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	return ln.Addr().(*net.TCPAddr).Port
}

func waitHTTP(t *testing.T, port int, host string, want int) error {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	var last int
	for time.Now().Before(deadline) {
		last = curlCode(t, port, host)
		if last == want {
			return nil
		}
		time.Sleep(300 * time.Millisecond)
	}
	return fmt.Errorf("host %s: want %d last %d", host, want, last)
}

func curlCode(t *testing.T, port int, host string) int {
	t.Helper()
	return curlPath(t, port, host, "/up")
}

func curlPath(t *testing.T, port int, host, path string) int {
	t.Helper()
	out, err := exec.Command("curl", "-s", "-o", "/dev/null", "-m", "8", "-w", "%{http_code}", "-H", "Host: "+host, fmt.Sprintf("http://127.0.0.1:%d%s", port, path)).Output()
	if err != nil {
		return 0
	}
	var code int
	fmt.Sscanf(string(out), "%d", &code)
	return code
}
