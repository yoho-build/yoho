package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

const yamlSrc = `
app: shop
servers:
  web1:
    ssh: deploy@1.2.3.4:22
    labels: {zone: a}
destinations:
  production:
    servers: [web1]
    env:
      TAG: v1
builder:
  location: remote
  remote: build@10.0.0.2
backups:
  targets:
    s3: {repository: "s3:bucket/x", password_secret: RESTIC_PW}
  jobs:
    nightly: {destination: production, target: s3, schedule: "*-*-* 03:00:00"}
secrets:
  providers:
    op: {type: op}
  values:
    DB_PASSWORD: {provider: op, ref: "op://v/i/f"}
`

const tomlSrc = `
app = "shop"

[servers.web1]
ssh = "deploy@1.2.3.4:22"
labels = { zone = "a" }

[destinations.production]
servers = ["web1"]
env = { TAG = "v1" }

[builder]
location = "remote"
remote = "build@10.0.0.2"

[backups.targets.s3]
repository = "s3:bucket/x"
password_secret = "RESTIC_PW"

[backups.jobs.nightly]
destination = "production"
target = "s3"
schedule = "*-*-* 03:00:00"

[secrets.providers.op]
type = "op"

[secrets.values.DB_PASSWORD]
provider = "op"
ref = "op://v/i/f"
`

const jsonSrc = `{
  "app": "shop",
  "servers": {"web1": {"ssh": "deploy@1.2.3.4:22", "labels": {"zone": "a"}}},
  "destinations": {"production": {"servers": ["web1"], "env": {"TAG": "v1"}}},
  "builder": {"location": "remote", "remote": "build@10.0.0.2"},
  "backups": {
    "targets": {"s3": {"repository": "s3:bucket/x", "password_secret": "RESTIC_PW"}},
    "jobs": {"nightly": {"destination": "production", "target": "s3", "schedule": "*-*-* 03:00:00"}}
  },
  "secrets": {"providers": {"op": {"type": "op"}}, "values": {"DB_PASSWORD": {"provider": "op", "ref": "op://v/i/f"}}}
}`

const jsoncSrc = `// Yoho file
{
  /* block */
  "app": "shop",
  "servers": {"web1": {"ssh": "deploy@1.2.3.4:22", "labels": {"zone": "a"},},},
  "destinations": {"production": {"servers": ["web1"], "env": {"TAG": "v1"}}},
  "builder": {"location": "remote", "remote": "build@10.0.0.2"},
  "backups": {
    "targets": {"s3": {"repository": "s3:bucket/x", "password_secret": "RESTIC_PW"}},
    "jobs": {"nightly": {"destination": "production", "target": "s3", "schedule": "*-*-* 03:00:00"}}
  },
  "secrets": {"providers": {"op": {"type": "op"}}, "values": {"DB_PASSWORD": {"provider": "op", "ref": "op://v/i/f"}}},
}`

func TestParseAllFormatsEquivalent(t *testing.T) {
	var ref *Config
	for name, src := range map[string]string{"yaml": yamlSrc, "toml": tomlSrc, "json": jsonSrc, "jsonc": jsoncSrc} {
		c, err := Parse([]byte(src), name)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if ref == nil {
			ref = c
			continue
		}
		if !reflect.DeepEqual(ref, c) {
			t.Errorf("%s differs from yaml:\n%+v\n%+v", name, c, ref)
		}
	}
	if ref.Destinations["production"].Runtime != "compose" || ref.Transport.Mode != "auto" ||
		ref.RetainReleases != 5 || ref.Setup.User != "yoho" || ref.Hooks.Path != ".yoho/hooks" {
		t.Errorf("defaults not applied: %+v", ref)
	}
	if errs := Validate(ref); len(errs) != 0 {
		t.Errorf("unexpected validation errors: %v", errs)
	}
}

func TestUnknownKeyPath(t *testing.T) {
	cases := map[string]string{
		"app: a\nservers: {s: {ssh: x, bogus: 1}}\ndestinations: {d: {servers: [s]}}\n": `servers.s.bogus`,
		"app: a\nnope: 1\n": `"nope"`,
		"app: a\ndestinations: {d: {servers: [s], proxy: {htpp_port: 1}}}\n": `destinations.d.proxy.htpp_port`,
		`{"app":"a","backups":{"jobs":{"j":{"x":1}}}}`:                       `backups.jobs.j.x`,
	}
	for src, want := range cases {
		_, err := Parse([]byte(src), "t")
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("want error containing %s, got %v", want, err)
		}
	}
}

func TestTypeErrorHasField(t *testing.T) {
	_, err := Parse([]byte("app: a\nretain_releases: many\n"), "t")
	if err == nil || !strings.Contains(err.Error(), "retain_releases") {
		t.Errorf("got %v", err)
	}
}

// TestTypeErrorWording: type errors name the full path (with map keys),
// say what a value looks like rather than a Go type, never echo the value,
// and for secrets.values point at .yoho/secrets.
func TestTypeErrorWording(t *testing.T) {
	cases := map[string][]string{
		"app: a\nsecrets:\n  values:\n    DB_PASSWORD: hunter2\n": {
			"secrets.values.DB_PASSWORD: expected a mapping like {provider: vault, ref: ...}, got a string",
			"hint: ", ".yoho/secrets", "DB_PASSWORD=$(",
		},
		"app: a\nservers: {s: {ssh: x, sudo: [1]}}\n": {"servers.s.sudo: expected true or false, got a list"},
		"app: a\nretain_releases: many\n":             {"retain_releases: expected a whole number, got a string"},
	}
	for src, wants := range cases {
		_, err := Parse([]byte(src), "t")
		if err == nil {
			t.Fatalf("%q: no error", src)
		}
		for _, w := range wants {
			if !strings.Contains(err.Error(), w) {
				t.Errorf("%q: want %q in %v", src, w, err)
			}
		}
		if strings.Contains(err.Error(), "hunter2") || strings.Contains(err.Error(), "config.") {
			t.Errorf("%q: leaks a value or Go type: %v", src, err)
		}
	}
}

func TestValidateMessages(t *testing.T) {
	c, err := Parse([]byte(`
app: Bad_App
servers: {a: {ssh: x}, b: {ssh: y}}
destinations:
  prod: {servers: [a, b]}
  stg: {servers: [ghost]}
  sw: {servers: [a, b], runtime: swarm}
builder: {location: remote}
backups:
  jobs: {j: {destination: nope, target: nowhere}}
secrets:
  values: {K: {provider: missing, ref: r}}
`), "t")
	if err != nil {
		t.Fatal(err)
	}
	var all []string
	for _, e := range Validate(c) {
		all = append(all, e.Error())
	}
	joined := strings.Join(all, "\n")
	for _, want := range []string{
		"app", RolesMessage,
		`unknown Server "ghost"`, "builder.remote is required",
		`unknown Destination "nope"`, `unknown Backup Target "nowhere"`, `unknown provider "missing"`,
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("missing %q in:\n%s", want, joined)
		}
	}
	if strings.Contains(joined, "destinations.sw") {
		t.Errorf("swarm with several Servers must be valid:\n%s", joined)
	}
}

func TestDest(t *testing.T) {
	c := &Config{Destinations: map[string]Destination{"p": {Servers: []string{"a"}}}}
	if _, err := c.Dest(""); err != nil {
		t.Error(err)
	}
	if _, err := c.Dest("x"); err == nil {
		t.Error("want error")
	}
	c.Destinations["q"] = Destination{}
	if _, err := c.Dest(""); err == nil {
		t.Error("want error for ambiguous")
	}
}

func TestFind(t *testing.T) {
	dir := t.TempDir()
	if _, err := Find(dir); err == nil {
		t.Error("want not found")
	}
	os.WriteFile(filepath.Join(dir, "yoho.toml"), []byte("app='a'"), 0o644)
	p, err := Find(dir)
	if err != nil || filepath.Base(p) != "yoho.toml" {
		t.Fatal(p, err)
	}
	os.WriteFile(filepath.Join(dir, "yoho.yml"), []byte("app: a"), 0o644)
	if _, err := Find(dir); err == nil {
		t.Error("want error for several")
	}
}

func TestSecretRefs(t *testing.T) {
	var e ServiceExt
	if err := json.Unmarshal([]byte(`{"secrets":{"Z_NAME":"B","A_NAME":"A"}}`), &e); err != nil {
		t.Fatal(err)
	}
	want := SecretRefs{{"A_NAME", "A"}, {"Z_NAME", "B"}}
	if !reflect.DeepEqual(e.Secrets, want) {
		t.Errorf("map form: %v", e.Secrets)
	}
	var l ServiceExt
	if err := json.Unmarshal([]byte(`{"secrets":["DB","PW:DB_PASSWORD"]}`), &l); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(l.Secrets, SecretRefs{{"DB", "DB"}, {"PW", "DB_PASSWORD"}}) {
		t.Errorf("list form: %v", l.Secrets)
	}
	b, _ := json.Marshal(l.Secrets)
	if string(b) != `{"DB":"DB","PW":"DB_PASSWORD"}` {
		t.Errorf("marshal: %s", b)
	}
	if err := json.Unmarshal([]byte(`{"secrets":"x"}`), &e); err == nil {
		t.Error("want error")
	}
	if err := json.Unmarshal([]byte(`{"secrets":[":K"]}`), &e); err == nil {
		t.Error("want error for empty name")
	}
}

func TestDecodeServiceExtUnknown(t *testing.T) {
	_, err := DecodeServiceExt(map[string]any{"proxy": map[string]any{"hots": []any{"a"}}})
	if err == nil || !strings.Contains(err.Error(), "proxy.hots") {
		t.Errorf("got %v", err)
	}
}

func TestSchema(t *testing.T) {
	b, err := Schema()
	if err != nil {
		t.Fatal(err)
	}
	var v map[string]any
	if err := json.Unmarshal(b, &v); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), `"destinations"`) || !strings.Contains(string(b), "2020-12") {
		t.Error("schema lacks destinations or version")
	}
	b, err = ServiceExtSchema()
	if err != nil || !json.Valid(b) {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), `"oneOf"`) {
		t.Error("SecretRefs oneOf missing from x-yoho schema")
	}
}

func TestValidateRoot(t *testing.T) {
	c, err := Parse([]byte(`
app: a
servers: {a: {ssh: x, root: rel}, b: {ssh: y}, c: {ssh: z, root: /srv/yoho}}
destinations:
  d: {servers: [b, c], runtime: swarm}
`), "t")
	if err != nil {
		t.Fatal(err)
	}
	var all []string
	for _, e := range Validate(c) {
		all = append(all, e.Error())
	}
	j := strings.Join(all, "\n")
	if !strings.Contains(j, "must be an absolute path") || !strings.Contains(j, "share the same root") {
		t.Errorf("got:\n%s", j)
	}
}

func TestAuthorizedKeysEmptyListIsNotUnset(t *testing.T) {
	for name, src := range map[string]string{
		"yaml": "app: a\nsetup:\n  authorized_keys: []\n",
		"toml": "app = \"a\"\n[setup]\nauthorized_keys = []\n",
		"json": `{"app":"a","setup":{"authorized_keys":[]}}`,
	} {
		c, err := Parse([]byte(src), name)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if c.Setup.AuthorizedKeys == nil || len(c.Setup.AuthorizedKeys) != 0 {
			t.Errorf("%s: authorized_keys = %#v, want non-nil empty", name, c.Setup.AuthorizedKeys)
		}
	}
	c, err := Parse([]byte("app: a\n"), "yaml")
	if err != nil {
		t.Fatal(err)
	}
	if c.Setup.AuthorizedKeys != nil {
		t.Errorf("unset authorized_keys = %#v, want nil", c.Setup.AuthorizedKeys)
	}
}

func TestServiceProxyHealthSettings(t *testing.T) {
	for _, tc := range []struct {
		name   string
		values map[string]any
		valid  bool
	}{
		{"omitted", map[string]any{}, true},
		{"valid", map[string]any{"health_port": 9090, "health_timeout": "750ms"}, true},
		{"minimum", map[string]any{"health_port": 1, "health_timeout": "1ns"}, true},
		{"maximum", map[string]any{"health_port": 65535, "health_timeout": "1m30s"}, true},
		{"zero port", map[string]any{"health_port": 0}, false},
		{"negative port", map[string]any{"health_port": -1}, false},
		{"large port", map[string]any{"health_port": 65536}, false},
		{"fraction port", map[string]any{"health_port": 1.5}, false},
		{"string port", map[string]any{"health_port": "9090"}, false},
		{"empty timeout", map[string]any{"health_timeout": ""}, false},
		{"zero timeout", map[string]any{"health_timeout": "0s"}, false},
		{"negative timeout", map[string]any{"health_timeout": "-1s"}, false},
		{"unitless timeout", map[string]any{"health_timeout": "2"}, false},
		{"number timeout", map[string]any{"health_timeout": 2}, false},
		{"overflow timeout", map[string]any{"health_timeout": "999999999999h"}, false},
		{"malformed timeout", map[string]any{"health_timeout": "2s; touch /tmp/x"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e, err := DecodeServiceExt(map[string]any{"proxy": tc.values})
			if err == nil {
				err = e.Proxy.ValidateHealthCheck()
			}
			if (err == nil) != tc.valid {
				t.Fatalf("validation = %v, valid %v", err, tc.valid)
			}
		})
	}
	b, err := ServiceExtSchema()
	if err != nil {
		t.Fatal(err)
	}
	var s map[string]any
	if err = json.Unmarshal(b, &s); err != nil {
		t.Fatal(err)
	}
	p := s["$defs"].(map[string]any)["ServiceProxy"].(map[string]any)["properties"].(map[string]any)
	port := p["health_port"].(map[string]any)
	if port["minimum"] != float64(1) || port["maximum"] != float64(65535) {
		t.Fatalf("port schema %v", port)
	}
	if p["health_timeout"].(map[string]any)["type"] != "string" {
		t.Fatalf("timeout schema %v", p["health_timeout"])
	}
	if _, ok := p["custom_domains"]; !ok {
		t.Fatal("schema lacks custom_domains")
	}
}

func TestServiceProxyCustomDomains(t *testing.T) {
	ok := func(p ServiceProxy) {
		t.Helper()
		if err := p.Validate(); err != nil {
			t.Fatalf("valid: %v", err)
		}
	}
	bad := func(p ServiceProxy, want string) {
		t.Helper()
		err := p.Validate()
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("err = %v, want %q", err, want)
		}
	}
	ok(ServiceProxy{Hosts: []string{"shop.example.com"}, TLS: true})
	ok(ServiceProxy{TLS: true, CustomDomains: &CustomDomains{Allow: "/custom-domains/allow"}})
	ok(ServiceProxy{TLS: true, CustomDomains: &CustomDomains{Allow: "http://allow.internal/check"}})
	ok(ServiceProxy{TLS: true, CustomDomains: &CustomDomains{Allow: "https://allow.example.com/check?ok=1"}})
	bad(ServiceProxy{TLS: true}, "tls requires hosts or custom_domains.allow")
	bad(ServiceProxy{CustomDomains: &CustomDomains{}}, "allow is required")
	bad(ServiceProxy{CustomDomains: &CustomDomains{Allow: "/check"}}, "requires tls: true")
	bad(ServiceProxy{TLS: true, Hosts: []string{"shop.example.com"}, CustomDomains: &CustomDomains{Allow: "/check"}}, "cannot be set with proxy.hosts")
	bad(ServiceProxy{TLS: true, CustomDomains: &CustomDomains{Allow: "ftp://x/check"}}, "must use http or https")
	bad(ServiceProxy{TLS: true, CustomDomains: &CustomDomains{Allow: "http://"}}, "missing a host")
	bad(ServiceProxy{TLS: true, CustomDomains: &CustomDomains{Allow: "//evil.example/check"}}, "path or an absolute")
	bad(ServiceProxy{TLS: true, CustomDomains: &CustomDomains{Allow: "check"}}, "path or an absolute")
	bad(ServiceProxy{TLS: true, CustomDomains: &CustomDomains{Allow: "https://ci:sekret@allow.example.com/check"}}, "must not contain credentials")
	e, err := DecodeServiceExt(map[string]any{"proxy": map[string]any{"tls": true, "custom_domains": map[string]any{"allow": "/allow"}}})
	if err != nil {
		t.Fatal(err)
	}
	if e.Proxy.CustomDomainsAllow() != "/allow" {
		t.Fatalf("decoded allow %q", e.Proxy.CustomDomainsAllow())
	}
}

func TestValidateRcloneConfigSecret(t *testing.T) {
	targets := map[string]BackupTarget{
		"od":       {Type: "archive", Repository: "od:backups", RcloneConfigSecret: "RCLONE_CONF", EnvSecrets: []string{"RCLONE_CONFIG_OD_TYPE"}},
		"restic":   {Repository: "rclone:gd:restic", PasswordSecret: "PW", RcloneConfigSecret: "RCLONE_CONF"},
		"local":    {Type: "archive", Repository: "/srv/backups", RcloneConfigSecret: "RCLONE_CONF"},
		"s3":       {Repository: "s3:s3.amazonaws.com/b", RcloneConfigSecret: "RCLONE_CONF"},
		"badkey":   {Type: "archive", Repository: "od:x", RcloneConfigSecret: "bad-key"},
		"conflict": {Type: "archive", Repository: "od:x", PasswordSecret: "SAME", RcloneConfigSecret: "SAME"},
	}
	c := &Config{Backups: BackupsConfig{Targets: targets}}
	var all []string
	for _, e := range Validate(c) {
		if strings.Contains(e.Error(), "rclone_config_secret") {
			all = append(all, e.Error())
		}
	}
	joined := strings.Join(all, "\n")
	for _, bad := range []string{"local", "s3", "badkey", "conflict"} {
		if !strings.Contains(joined, "backups.targets."+bad+".rclone_config_secret") {
			t.Errorf("target %s not rejected:\n%s", bad, joined)
		}
	}
	for _, ok := range []string{"backups.targets.od.", "backups.targets.restic."} {
		if strings.Contains(joined, ok) {
			t.Errorf("valid target rejected:\n%s", joined)
		}
	}
}

func TestRcloneWarningsAcrossDestinations(t *testing.T) {
	c := &Config{Backups: BackupsConfig{
		Targets: map[string]BackupTarget{"a": {RcloneConfigSecret: "RCLONE_CONF"}, "b": {RcloneConfigSecret: "RCLONE_CONF"}, "own": {RcloneConfigSecret: "OTHER_CONF"}},
		Jobs:    map[string]BackupJob{"one": {Target: "a", Destination: "a"}, "two": {Target: "b", Destination: "b"}, "three": {Target: "a", Destination: "a"}, "four": {Target: "own", Destination: "c"}},
	}}
	warnings := RcloneWarnings(c)
	if len(warnings) != 1 || warnings[0] != "rclone_config_secret RCLONE_CONF is used by Destinations a and b; OAuth remotes rotate refresh tokens, so give each Destination its own authorized remote/secret" {
		t.Fatalf("warnings: %v", warnings)
	}
	delete(c.Backups.Jobs, "two")
	if warnings := RcloneWarnings(c); len(warnings) != 0 {
		t.Fatalf("same Destination warned: %v", warnings)
	}
}

func TestTLSStagingRequiresTLS(t *testing.T) {
	p := ServiceProxy{TLSStaging: true}
	if err := p.Validate(); err == nil || !strings.Contains(err.Error(), "tls_staging requires tls: true") {
		t.Fatalf("got %v", err)
	}
	p.TLS = true
	p.Hosts = []string{"example.com"}
	if err := p.Validate(); err != nil {
		t.Fatal(err)
	}
}

func TestServiceProxyPathPrefixes(t *testing.T) {
	raw := map[string]any{
		"proxy": map[string]any{
			"hosts":             []any{"app.example.com"},
			"path_prefixes":     []any{"/v1", "/healthz", "/mcp"},
			"strip_path_prefix": false,
			"port":              8080,
		},
	}
	ext, err := DecodeServiceExt(raw)
	if err != nil {
		t.Fatal(err)
	}
	if ext.Proxy == nil || len(ext.Proxy.PathPrefixes) != 3 || ext.Proxy.StripPathPrefixEnabled() {
		t.Fatalf("decoded proxy: %+v", ext.Proxy)
	}
	if err := ext.Proxy.Validate(); err != nil {
		t.Fatalf("valid path_prefixes rejected: %v", err)
	}
	if ext.Proxy.ServesRootPath() {
		t.Fatal("non-root path_prefixes reported ServesRootPath=true")
	}

	// Default StripPathPrefix is true and empty PathPrefixes serves "/".
	def := ServiceProxy{Hosts: []string{"app.example.com"}}
	if !def.StripPathPrefixEnabled() || !def.ServesRootPath() {
		t.Fatalf("default proxy helpers wrong: strip=%v root=%v", def.StripPathPrefixEnabled(), def.ServesRootPath())
	}

	// Invalid path prefixes.
	for _, bad := range [][]string{
		{""},
		{"v1"},
		{" /v1"},
		{"/v1 "},
		{"//evil"},
		{"/v1,/v2"},
		{`/v1"x`},
		{"/v1?a=1"},
		{"/v1#frag"},
		{"/release%20notes"},
		{"/v1/../v2"},
		{"/v1/./v2"},
		{"/."},
		{"/v1/."},
		{"/v1//v2"},
		{"/v1\n"},
		{"/v1", "/v1/"},
	} {
		p := ServiceProxy{Hosts: []string{"app.example.com"}, PathPrefixes: bad}
		if err := p.Validate(); err == nil {
			t.Errorf("invalid path_prefixes %q accepted", bad)
		}
	}

	// TLS requires serving the root path "/".
	for _, tc := range []struct {
		name string
		p    ServiceProxy
		want bool
	}{
		{"tls non-root rejected", ServiceProxy{Hosts: []string{"app.example.com"}, PathPrefixes: []string{"/v1"}, TLS: true}, false},
		{"ssl non-root rejected", func() ServiceProxy {
			v := true
			return ServiceProxy{Hosts: []string{"app.example.com"}, PathPrefixes: []string{"/v1"}, SSL: &v}
		}(), false},
		{"custom_domains non-root rejected", ServiceProxy{PathPrefixes: []string{"/v1"}, TLS: true, CustomDomains: &CustomDomains{Allow: "/allow"}}, false},
		{"tls with root and prefix allowed", ServiceProxy{Hosts: []string{"app.example.com"}, PathPrefixes: []string{"/", "/v1"}, TLS: true}, true},
		{"no tls with non-root allowed", ServiceProxy{Hosts: []string{"app.example.com"}, PathPrefixes: []string{"/v1"}}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.p.Validate()
			if (err == nil) != tc.want {
				t.Fatalf("want ok=%v, got err=%v", tc.want, err)
			}
		})
	}

	schema, err := ServiceExtSchema()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(schema), `"path_prefixes"`) || !strings.Contains(string(schema), `"strip_path_prefix"`) {
		t.Fatalf("schema missing path_prefixes or strip_path_prefix: %s", schema)
	}
}
