package proxy

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// fakeFlock is a flock(1) with real flock(2) locks (testdata/fakeflock), so
// script tests lock as a Server does.
var fakeFlock string

// fakeTemplate is the helper the fake docker pipes every -f/--format through,
// so scripts see real Docker template output.
var fakeTemplate string

// isolatedEnv marks a test binary started by isolated to run one case.
// fakeTemplateEnv hands that child the parent's helper binary.
const (
	isolatedEnv     = "YOHO_PROXY_TEST_ISOLATED"
	fakeTemplateEnv = "YOHO_PROXY_TEST_FAKETEMPLATE"
	fakeFlockEnv    = "YOHO_PROXY_TEST_FAKEFLOCK"
)

func TestMain(m *testing.M) {
	if path := os.Getenv(fakeTemplateEnv); path != "" {
		fakeTemplate = path
		fakeFlock = os.Getenv(fakeFlockEnv)
		os.Exit(m.Run())
	}
	dir, err := os.MkdirTemp("", "yoho-faketemplate-")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	fakeTemplate = filepath.Join(dir, "faketemplate")
	gobin, err := exec.LookPath("go")
	if err != nil {
		fmt.Fprintln(os.Stderr, "go toolchain not found:", err)
		os.Exit(1)
	}
	cmd := exec.Command(gobin, "build", "-o", fakeTemplate, "./testdata/faketemplate")
	if out, err := cmd.CombinedOutput(); err != nil {
		fmt.Fprintf(os.Stderr, "build faketemplate: %v\n%s", err, out)
		os.Exit(1)
	}
	fakeFlock = filepath.Join(dir, "flock")
	cmd = exec.Command(gobin, "build", "-o", fakeFlock, "./testdata/fakeflock")
	if out, err := cmd.CombinedOutput(); err != nil {
		fmt.Fprintf(os.Stderr, "build fakeflock: %v\n%s", err, out)
		os.Exit(1)
	}
	code := m.Run()
	os.RemoveAll(dir)
	os.Exit(code)
}

// isolated runs the calling (sub)test in its own test process, in parallel
// with its siblings. The script tests share process-wide state (release.Root,
// PATH, DOCKER_STATE), so a separate process is what makes cases independent.
// It returns true in the parent, which has then checked the child's result;
// the caller returns. In the child it returns false and the case runs.
func isolated(t *testing.T) bool {
	t.Helper()
	if os.Getenv(isolatedEnv) == "1" {
		return false
	}
	t.Parallel()
	parts := strings.Split(t.Name(), "/")
	for i, p := range parts {
		parts[i] = "^" + regexp.QuoteMeta(p) + "$"
	}
	cmd := exec.Command(os.Args[0], "-test.run", strings.Join(parts, "/"), "-test.count=1", "-test.v")
	cmd.Env = append(os.Environ(), isolatedEnv+"=1", fakeTemplateEnv+"="+fakeTemplate, fakeFlockEnv+"="+fakeFlock)
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	err := cmd.Run()
	if err != nil {
		t.Fatalf("isolated case failed: %v\n%s", err, out.String())
	}
	// A pattern that matches nothing exits 0; demand the case's own PASS.
	if !strings.Contains(out.String(), "--- PASS: "+t.Name()+" ") {
		t.Fatalf("isolated case did not run:\n%s", out.String())
	}
	return true
}
