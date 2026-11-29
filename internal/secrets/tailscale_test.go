package secrets

import (
	"strings"
	"testing"
)

func TestRedactTailscaleKeys(t *testing.T) {
	for _, in := range []string{
		"key tskey-auth-kAbCdEf1CNTRL-0123456789abcdefABCDEF here",
		"TS_AUTHKEY=tskey-client-kXyZ-secret?ephemeral=true&preauthorized=true",
		"tskey-0123456789abcdef",
	} {
		out := RedactTailscaleKeys(in)
		if strings.Contains(out, "tskey-") && !strings.Contains(out, "[REDACTED:tskey]") || strings.Contains(out, "secret") || strings.Contains(out, "0123456789") {
			t.Errorf("%q -> %q", in, out)
		}
	}
	if got := RedactTailscaleKeys("no keys here"); got != "no keys here" {
		t.Fatal(got)
	}
}
