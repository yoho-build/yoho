package proxy

import (
	"os/exec"
	"regexp"
	"strings"
	"testing"
)

var funcDefRE = regexp.MustCompile(`(?m)^\s*([A-Za-z_][A-Za-z0-9_]*)\(\)\s*\{`)

// TestGeneratedScriptsPassShAndDoNotCallMutatingFunctionsInConditions parses
// every generated script with sh -n, and fails when a shell function that is
// not a q_* query is called where sh suspends `set -e`: after if, while,
// until, !, && or ||. Inside such a call a failing command would not stop the
// function.
func TestGeneratedScriptsPassShAndDoNotCallMutatingFunctionsInConditions(t *testing.T) {
	if isolated(t) {
		return
	}
	for name, script := range generatedScripts(t) {
		cmd := exec.Command("sh", "-n")
		cmd.Stdin = strings.NewReader(script)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%s: %v\n%s", name, err, out)
		}
		for _, m := range funcDefRE.FindAllStringSubmatch(script, -1) {
			fn := m[1]
			if strings.HasPrefix(fn, "q_") {
				continue
			}
			bad := regexp.MustCompile(`(\bif|\bwhile|\buntil|!|&&|\|\|)\s+` + regexp.QuoteMeta(fn) + `(\s|;|$)`)
			if loc := bad.FindStringIndex(script); loc != nil {
				t.Errorf("%s calls %s in a condition: %q", name, fn, script[loc[0]:loc[1]])
			}
		}
	}
}

// TestQueryFunctionsOnlyRead keeps q_* functions free of Docker or file
// mutations, so calling them in a condition is safe.
func TestQueryFunctionsOnlyRead(t *testing.T) {
	if isolated(t) {
		return
	}
	body := regexp.MustCompile(`(?m)^(q_[a-z_]+)\(\) \{(.*)$`)
	mut := regexp.MustCompile(`docker (rm|rename|start|stop|run|network connect|pull)\b|\brm -|\bmv |\bln |>>? *"`)
	for name, script := range generatedScripts(t) {
		for _, m := range body.FindAllStringSubmatch(script, -1) {
			if mut.MatchString(m[2]) {
				t.Errorf("%s: %s mutates: %s", name, m[1], m[2])
			}
		}
	}
}
