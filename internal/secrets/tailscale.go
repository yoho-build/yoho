package secrets

import "regexp"

// tailscaleKeyRe matches Tailscale auth keys and OAuth client secrets
// (tskey-auth-…, tskey-client-…, and older tskey-… keys), with any
// "?ephemeral=…&preauthorized=…" options a client secret may carry.
var tailscaleKeyRe = regexp.MustCompile(`tskey-[A-Za-z0-9_-]+(\?[A-Za-z0-9=&_-]*)?`)

// RedactTailscaleKeys masks every Tailscale auth key in s, so a key read
// from a file never reaches output or logs even if an error quotes it.
func RedactTailscaleKeys(s string) string {
	return tailscaleKeyRe.ReplaceAllString(s, "[REDACTED:tskey]")
}
