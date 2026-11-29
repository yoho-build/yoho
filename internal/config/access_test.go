package config

import (
	"strings"
	"testing"
)

func TestValidateScopedAccess(t *testing.T) {
	c, err := Parse([]byte(`
app: a
servers: {a: {ssh: deb@home}, b: {ssh: y}}
destinations:
  ok: {servers: [a], access: scoped, gate_user: team-gate, ssh: {via: cloudflare, hostname: ssh.example.com}}
  bad: {servers: [a, b], runtime: swarm, access: open, gate_user: "Root!", ssh: {via: tailscale, hostname: "x.com;id"}}
  swarm: {servers: [a], runtime: swarm, access: scoped}
`), "t")
	if err != nil {
		t.Fatal(err)
	}
	var all []string
	for _, e := range Validate(c) {
		all = append(all, e.Error())
	}
	j := strings.Join(all, "\n")
	for _, want := range []string{
		`destinations.bad.access "open" must be operator or scoped`,
		`destinations.bad.gate_user "Root!"`,
		`destinations.bad.ssh.via "tailscale" must be cloudflare`,
		`destinations.bad.ssh.hostname "x.com;id"`,
		"destinations.bad.ssh: one hostname reaches one Server",
		"destinations.swarm: access: scoped supports the compose runtime only",
	} {
		if !strings.Contains(j, want) {
			t.Errorf("missing %q in:\n%s", want, j)
		}
	}
	if strings.Contains(j, "destinations.ok") {
		t.Errorf("ok Destination rejected:\n%s", j)
	}
	b, _ := Schema()
	for _, want := range []string{`"access"`, `"gate_user"`, `"hostname"`, `"cloudflare"`} {
		if !strings.Contains(string(b), want) {
			t.Errorf("schema lacks %s", want)
		}
	}
}

func TestValidateGateNetwork(t *testing.T) {
	c, err := Parse([]byte(`
app: a
servers: {a: {ssh: deb@home:2222}}
destinations:
  ts: {servers: [a], access: scoped, gate_network: tailscale, gate_address: web-1.tail1234.ts.net}
  ip: {servers: [a], gate_network: public, gate_address: "100.64.0.7"}
  v6: {servers: [a], gate_address: "[fd7a:115c:a1e0::7]:22"}
  bad: {servers: [a], gate_network: wireguard, gate_address: "yoho-gate@host;id", gate_tsnet_control_url: "ftp://x"}
  hs: {servers: [a], gate_network: tsnet, gate_tsnet_control_url: "https://headscale.example.com"}
`), "t")
	if err != nil {
		t.Fatal(err)
	}
	var all []string
	for _, e := range Validate(c) {
		all = append(all, e.Error())
	}
	j := strings.Join(all, "\n")
	for _, want := range []string{
		`destinations.bad.gate_network "wireguard" must be tsnet, public or tailscale`,
		`destinations.bad.gate_address "yoho-gate@host;id" must be a host or host:port`,
		`destinations.bad.gate_tsnet_control_url "ftp://x" must be an http(s) URL`,
	} {
		if !strings.Contains(j, want) {
			t.Errorf("missing %q in:\n%s", want, j)
		}
	}
	for _, ok := range []string{"destinations.ts", "destinations.ip", "destinations.v6", "destinations.hs"} {
		if strings.Contains(j, ok) {
			t.Errorf("%s rejected:\n%s", ok, j)
		}
	}
	b, _ := Schema()
	for _, want := range []string{`"gate_network"`, `"gate_address"`, `"tailscale"`} {
		if !strings.Contains(string(b), want) {
			t.Errorf("schema lacks %s", want)
		}
	}
}
