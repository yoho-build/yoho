package proxy

import (
	"crypto/sha256"
	"encoding/csv"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"sort"
	"strings"
	"time"
)

const (
	caddyGraceDefault  = 30 * time.Second
	caddyTryDuration   = 5 * time.Second
	caddyRefresh       = time.Second
	caddyAskTimeout    = 2 * time.Second
	caddyBufferDefault = int64(1 << 20)
	letsEncryptStaging = "https://acme-staging-v02.api.letsencrypt.org/directory"
	caddyAskListen     = "127.0.0.1:9180"
)

var caddyPrivateRanges = []string{"192.168.0.0/16", "172.16.0.0/12", "10.0.0.0/8", "127.0.0.1/8", "fd00::/8", "::1"}

// Render builds a deterministic Caddy JSON config for settings and routes.
// Keys and routes are sorted. The same input always yields the same bytes.
func Render(settings Settings, routes []RouteSpec) ([]byte, error) {
	entries, err := expandEntries(routes)
	if err != nil {
		return nil, err
	}
	for _, rt := range routes {
		if err := validateRouteName(rt.Name); err != nil {
			return nil, err
		}
	}
	if err := CheckCaddy(settings, routes); err != nil {
		return nil, err
	}
	if err := requireTargets(routes); err != nil {
		return nil, err
	}
	cfg := map[string]any{
		"admin": map[string]any{
			"listen":  "localhost:2019",
			"origins": []string{"localhost:2019"},
		},
		"logging": map[string]any{
			"logs": map[string]any{
				"default": map[string]any{
					"encoder": map[string]any{"format": "json"},
					"writer":  map[string]any{"output": "stdout"},
				},
			},
		},
		"apps": map[string]any{
			"http": httpApp(settings, entries),
		},
	}
	if tls := tlsApp(entries); tls != nil {
		cfg["apps"].(map[string]any)["tls"] = tls
	}
	raw, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return nil, err
	}
	raw = append(raw, '\n')
	id := CaddyGenID(raw)
	servers := cfg["apps"].(map[string]any)["http"].(map[string]any)["servers"].(map[string]any)
	if httpSrv, ok := servers["http"].(map[string]any); ok {
		httpSrv["@id"] = id
	}
	out, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(out, '\n'), nil
}

func CaddyGenID(configWithoutID []byte) string {
	sum := sha256.Sum256(configWithoutID)
	return "yoho-gen-" + hex.EncodeToString(sum[:])[:16]
}

func CaddyMarker(config []byte) (string, error) {
	var doc map[string]any
	if err := json.Unmarshal(config, &doc); err != nil {
		return "", err
	}
	apps, _ := doc["apps"].(map[string]any)
	http, _ := apps["http"].(map[string]any)
	servers, _ := http["servers"].(map[string]any)
	srv, _ := servers["http"].(map[string]any)
	id, _ := srv["@id"].(string)
	if id == "" {
		return "", fmt.Errorf("caddy config has no generation id")
	}
	return id, nil
}

type entry struct {
	spec    RouteSpec
	host    string
	prefix  string
	tls     bool
	staging bool
	class   int
	labels  int
}

func expandEntries(routes []RouteSpec) ([]entry, error) {
	type root struct {
		tls, staging bool
	}
	roots := map[string]root{}
	var pending []entry
	for _, rt := range routes {
		if rt.Name == "" {
			return nil, fmt.Errorf("proxy route name is required")
		}
		hosts, err := splitHosts(rt.Options.Hosts)
		if err != nil {
			return nil, fmt.Errorf("proxy route %s: %w", rt.Name, err)
		}
		prefixes := rt.Options.PathPrefixes
		if len(prefixes) == 0 {
			prefixes = []string{"/"}
		}
		for _, h := range hosts {
			class, labels := hostClass(h)
			for _, raw := range prefixes {
				p := normPrefix(raw)
				tlsOn := rt.Options.TLS || rt.Options.TLSOnDemandURL != ""
				e := entry{spec: rt, host: h, prefix: p, class: class, labels: labels, tls: tlsOn, staging: rt.Options.TLSStaging}
				if p == "/" {
					roots[h] = root{tls: tlsOn, staging: rt.Options.TLSStaging}
				}
				pending = append(pending, e)
			}
		}
	}
	for i := range pending {
		if r, ok := roots[pending[i].host]; ok {
			pending[i].tls = r.tls
			pending[i].staging = r.staging
		}
	}
	return pending, nil
}

func CheckCaddy(settings Settings, routes []RouteSpec) error {
	for _, rt := range routes {
		for _, p := range rt.Options.PathPrefixes {
			if strings.Contains(p, "*") {
				return fmt.Errorf("proxy route %s: path prefix %q contains '*', which Caddy treats as a wildcard; use a literal prefix", rt.Name, p)
			}
		}
	}
	if err := conflictingHostTLS(routes); err != nil {
		return err
	}
	entries, err := expandEntries(routes)
	if err != nil {
		return err
	}
	return validateEntries(settings, entries)
}

func requireTargets(routes []RouteSpec) error {
	for _, rt := range routes {
		if len(rt.Targets) == 0 {
			return fmt.Errorf("proxy route %s: at least one target is required", rt.Name)
		}
	}
	return nil
}

func conflictingHostTLS(routes []RouteSpec) error {
	type choice struct {
		staging bool
		name    string
	}
	seen := map[string]choice{}
	for _, rt := range routes {
		if !rt.Options.TLS && !rt.Options.TLSStaging && rt.Options.TLSOnDemandURL == "" {
			continue
		}
		hosts := rt.Options.Hosts
		if len(hosts) == 0 {
			hosts = []string{""}
		}
		for _, h := range hosts {
			key := strings.ToLower(h)
			if prev, ok := seen[key]; ok && prev.staging != rt.Options.TLSStaging {
				return fmt.Errorf("proxy host %s: tls_staging disagrees (%s and %s)", displayHost(h), prev.name, rt.Name)
			}
			seen[key] = choice{staging: rt.Options.TLSStaging, name: rt.Name}
		}
	}
	return nil
}

func validateEntries(settings Settings, entries []entry) error {
	seen := map[string]string{}
	var onDemand, onDemandName string
	anyTLS := false
	var errs []error
	for _, e := range entries {
		if e.spec.Options.MaxResponseBody != nil && *e.spec.Options.MaxResponseBody > 0 {
			errs = append(errs, fmt.Errorf("proxy route %s: max_response_body is not supported by the Caddy Proxy", e.spec.Name))
		}
		if e.spec.Options.TLSOnDemandURL != "" {
			if onDemand != "" && onDemand != e.spec.Options.TLSOnDemandURL {
				errs = append(errs, fmt.Errorf("%w: %s allows %q, %s allows %q", ErrOnDemandConflict, onDemandName, onDemand, e.spec.Name, e.spec.Options.TLSOnDemandURL))
			}
			onDemand, onDemandName = e.spec.Options.TLSOnDemandURL, e.spec.Name
		}
		if e.tls {
			anyTLS = true
			if strings.Contains(e.host, "*") {
				errs = append(errs, fmt.Errorf("proxy route %s: wildcard host %q cannot use TLS (DNS-01 is not supported)", e.spec.Name, e.host))
			}
		}
		key := strings.ToLower(e.host) + "\n" + strings.ToLower(e.prefix)
		if prev, ok := seen[key]; ok && prev != e.spec.Name {
			errs = append(errs, fmt.Errorf("proxy route %s: host %q path %q is already routed by %s", e.spec.Name, displayHost(e.host), e.prefix, prev))
		}
		seen[key] = e.spec.Name
	}
	if anyTLS && settings.HTTPSPort == 0 {
		errs = append(errs, fmt.Errorf("proxy: TLS requires a published https port (https_port is 0)"))
	}
	return errors.Join(errs...)
}

func displayHost(h string) string {
	if h == "" {
		return "(catch-all)"
	}
	return h
}

func httpApp(settings Settings, entries []entry) map[string]any {
	grace := caddyGraceDefault
	for _, e := range entries {
		if e.spec.Options.DrainTimeout > grace {
			grace = e.spec.Options.DrainTimeout
		}
	}
	app := map[string]any{
		"grace_period": int64(grace),
		"servers":      servers(settings, entries),
	}
	if settings.Metrics {
		app["metrics"] = map[string]any{"per_host": true}
	}
	return app
}

func servers(settings Settings, entries []entry) map[string]any {
	var plain, secure []entry
	tlsHosts := map[string]entry{}
	var tlsCatchAll bool
	var ask *entry
	for _, e := range entries {
		if e.spec.Options.TLSOnDemandURL != "" && ask == nil {
			cp := e
			ask = &cp
		}
		if e.tls {
			secure = append(secure, e)
			if e.host == "" {
				tlsCatchAll = true
			} else {
				tlsHosts[e.host] = e
			}
			continue
		}
		plain = append(plain, e)
	}
	var redirs []entry
	for h, e := range tlsHosts {
		redirs = append(redirs, entry{spec: e.spec, host: h, prefix: "/", class: e.class, labels: e.labels})
	}
	// Proxy entries and per-host redirects share one order. A TLS catch-all
	// redirect replaces the 404 and stays last so specific hosts match first.
	type placed struct {
		entry
		redirect bool
	}
	var rows []placed
	for _, e := range plain {
		rows = append(rows, placed{entry: e})
	}
	for _, e := range redirs {
		rows = append(rows, placed{entry: e, redirect: true})
	}
	sort.SliceStable(rows, func(i, j int) bool {
		return entryLess(rows[i].entry, rows[j].entry)
	})
	var httpRoutes []any
	for _, row := range rows {
		if row.redirect {
			httpRoutes = append(httpRoutes, redirectRoute(row.entry.host, settings.HTTPSPort))
			continue
		}
		httpRoutes = append(httpRoutes, proxyRoute(row.entry))
	}
	if tlsCatchAll {
		httpRoutes = append(httpRoutes, redirectRoute("", settings.HTTPSPort))
	} else {
		httpRoutes = append(httpRoutes, notFound())
	}
	srv := map[string]any{
		"http": listener(":80", httpRoutes, true, true),
	}
	if len(secure) > 0 {
		httpsRoutes := sortedRoutes(secure)
		httpsRoutes = append(httpsRoutes, notFound())
		srv["https"] = listener(":443", httpsRoutes, true, false)
	}
	if settings.Metrics {
		srv["metrics"] = listener(":9188", []any{caddyRoute(nil, []any{map[string]any{"handler": "metrics"}}, true)}, false, false)
	}
	if ask != nil {
		srv["ask"] = listener(caddyAskListen, []any{askRoute(*ask)}, false, false)
	}
	return srv
}

func listener(addr string, routes []any, logs, trust bool) map[string]any {
	s := map[string]any{
		"automatic_https": map[string]any{"disable_redirects": true},
		"listen":          []string{addr},
		"routes":          routes,
	}
	if logs {
		s["logs"] = map[string]any{}
	}
	if trust {
		s["trusted_proxies"] = map[string]any{
			"ranges": caddyPrivateRanges,
			"source": "static",
		}
	}
	return s
}
func sortedRoutes(entries []entry) []any {
	sortEntries(entries)
	out := make([]any, 0, len(entries))
	for _, e := range entries {
		out = append(out, proxyRoute(e))
	}
	return out
}

func sortEntries(entries []entry) {
	sort.SliceStable(entries, func(i, j int) bool { return entryLess(entries[i], entries[j]) })
}

func entryLess(a, b entry) bool {
	if a.class != b.class {
		return a.class < b.class
	}
	if a.labels != b.labels {
		return a.labels > b.labels
	}
	if len(a.prefix) != len(b.prefix) {
		return len(a.prefix) > len(b.prefix)
	}
	if a.prefix != b.prefix {
		return a.prefix > b.prefix
	}
	if a.host != b.host {
		return a.host < b.host
	}
	return a.spec.Name < b.spec.Name
}

func proxyRoute(e entry) map[string]any {
	var handle []any
	if e.spec.Options.StripPathPrefix == nil || *e.spec.Options.StripPathPrefix {
		if e.prefix != "/" {
			handle = append(handle, map[string]any{
				"handler":           "rewrite",
				"strip_path_prefix": e.prefix,
			})
		}
	}
	if e.spec.Options.MaxRequestBody != nil && *e.spec.Options.MaxRequestBody > 0 {
		handle = append(handle, map[string]any{
			"handler":  "request_body",
			"max_size": *e.spec.Options.MaxRequestBody,
		})
	}
	handle = append(handle, reverseProxy(e.spec, false))
	return caddyRoute(matchers(e.host, e.prefix), handle, true)
}

func reverseProxy(rt RouteSpec, ask bool) map[string]any {
	timeout := rt.Options.ResponseTimeout
	if ask {
		timeout = caddyAskTimeout
	} else if timeout <= 0 {
		timeout = caddyGraceDefault
	}
	drain := rt.Options.DrainTimeout
	if drain <= 0 {
		drain = caddyGraceDefault
	}
	h := map[string]any{
		"handler": "reverse_proxy",
		"load_balancing": map[string]any{
			"try_duration": int64(caddyTryDuration),
		},
		"stream_close_delay": int64(drain),
		"transport": map[string]any{
			"protocol":                "http",
			"response_header_timeout": int64(timeout),
		},
	}
	if name, port, ok := tasksUpstream(rt.Targets); ok && !ask {
		h["dynamic_upstreams"] = map[string]any{
			"name":    name,
			"port":    port,
			"refresh": int64(caddyRefresh),
			"source":  "a",
		}
	} else {
		var ups []any
		for _, t := range rt.Targets {
			ups = append(ups, map[string]any{"dial": t})
		}
		h["upstreams"] = ups
	}
	mem := caddyBufferDefault
	if rt.Options.BufferMemory != nil {
		mem = *rt.Options.BufferMemory
	}
	if rt.Options.BufferRequests != nil && *rt.Options.BufferRequests {
		h["request_buffers"] = mem
	}
	if rt.Options.BufferResponses != nil && *rt.Options.BufferResponses {
		h["response_buffers"] = mem
	}
	if ask {
		h["handle_response"] = []any{
			map[string]any{
				"match": map[string]any{"status_code": []int{200}},
				"routes": []any{map[string]any{"handle": []any{map[string]any{
					"handler": "static_response", "status_code": 200,
				}}}},
			},
			map[string]any{
				"routes": []any{map[string]any{"handle": []any{map[string]any{
					"handler": "static_response", "status_code": 403,
				}}}},
			},
		}
	}
	return h
}

func askRoute(e entry) map[string]any {
	allow := e.spec.Options.TLSOnDemandURL
	uri, dial, hostHeader, tls := askUpstream(allow, e.spec.Targets)
	spec := e.spec
	if dial != "" {
		spec.Targets = []string{dial}
	}
	rp := reverseProxy(spec, true)
	if tls {
		tr := rp["transport"].(map[string]any)
		tr["tls"] = map[string]any{}
	}
	handle := []any{
		map[string]any{"handler": "headers", "request": map[string]any{
			"set": map[string]any{"Host": []string{hostHeader}},
		}},
		map[string]any{"handler": "rewrite", "uri": uri},
		rp,
	}
	return caddyRoute(nil, handle, true)
}

// askUpstream maps Yoho's allow target onto the loopback ask bridge.
// A path is forwarded to the route's own targets. An absolute URL is
// forwarded to that host, keeping its path and query and adding host=.
func askUpstream(allow string, targets []string) (uri, dial, hostHeader string, tls bool) {
	hostQ := "host={http.request.uri.query.domain}"
	customer := "{http.request.uri.query.domain}"
	if strings.HasPrefix(allow, "/") {
		if strings.Contains(allow, "?") {
			return allow + "&" + hostQ, "", customer, false
		}
		return allow + "?" + hostQ, "", customer, false
	}
	u, err := url.Parse(allow)
	if err != nil || u.Host == "" {
		return "/?" + hostQ, "", customer, false
	}
	path := u.Path
	if path == "" {
		path = "/"
	}
	if u.RawQuery == "" {
		uri = path + "?" + hostQ
	} else {
		uri = path + "?" + u.RawQuery + "&" + hostQ
	}
	if u.Port() == "" {
		port := "80"
		if u.Scheme == "https" {
			port = "443"
		}
		dial = net.JoinHostPort(u.Hostname(), port)
	} else {
		dial = u.Host
	}
	return uri, dial, u.Hostname(), u.Scheme == "https"
}

func redirectRoute(host string, httpsPort int) map[string]any {
	loc := "https://{http.request.host}{http.request.uri}"
	if httpsPort > 0 && httpsPort != 443 {
		loc = fmt.Sprintf("https://{http.request.host}:%d{http.request.uri}", httpsPort)
	}
	return caddyRoute(matchers(host, "/"), []any{map[string]any{
		"handler":     "static_response",
		"headers":     map[string]any{"Location": []string{loc}},
		"status_code": 308,
	}}, true)
}

func notFound() map[string]any {
	return caddyRoute(nil, []any{map[string]any{
		"handler":     "static_response",
		"status_code": 404,
	}}, true)
}

func caddyRoute(match []any, handle []any, terminal bool) map[string]any {
	m := map[string]any{"handle": handle}
	if len(match) > 0 {
		m["match"] = match
	}
	if terminal {
		m["terminal"] = true
	}
	return m
}

// matchers AND host and path in one matcher set. Two array elements would
// OR them, so a foreign host could hit another route's path.
func matchers(host, prefix string) []any {
	one := map[string]any{}
	if host != "" {
		one["host"] = []string{host}
	}
	if prefix != "" && prefix != "/" {
		p := strings.TrimRight(prefix, "/")
		one["path"] = []string{p, p + "/*"}
	}
	if len(one) == 0 {
		return nil
	}
	return []any{one}
}

func tlsApp(entries []entry) map[string]any {
	prod, staging := map[string]bool{}, map[string]bool{}
	var onDemand *entry
	for i := range entries {
		e := &entries[i]
		if e.spec.Options.TLSOnDemandURL != "" && onDemand == nil {
			onDemand = e
		}
		if !e.tls || e.host == "" || strings.Contains(e.host, "*") {
			continue
		}
		if e.spec.Options.TLSOnDemandURL != "" {
			continue
		}
		if e.staging {
			staging[e.host] = true
		} else {
			prod[e.host] = true
		}
	}
	if len(prod) == 0 && len(staging) == 0 && onDemand == nil {
		return nil
	}
	var policies []any
	if p := subjectPolicy(prod, false); p != nil {
		policies = append(policies, p)
	}
	if p := subjectPolicy(staging, true); p != nil {
		policies = append(policies, p)
	}
	auto := map[string]any{}
	if onDemand != nil {
		pol := map[string]any{"on_demand": true}
		if onDemand.staging || onDemand.spec.Options.TLSStaging {
			pol["issuers"] = stagingIssuers()
		}
		policies = append(policies, pol)
		auto["on_demand"] = map[string]any{
			"permission": map[string]any{
				"endpoint": "http://127.0.0.1:9180/allow",
				"module":   "http",
			},
		}
	}
	if len(policies) > 0 {
		auto["policies"] = policies
	}
	return map[string]any{"automation": auto}
}

func subjectPolicy(hosts map[string]bool, staging bool) map[string]any {
	if len(hosts) == 0 {
		return nil
	}
	list := make([]string, 0, len(hosts))
	for h := range hosts {
		list = append(list, h)
	}
	sort.Strings(list)
	p := map[string]any{"subjects": list}
	if staging {
		p["issuers"] = stagingIssuers()
	}
	return p
}

func stagingIssuers() []any {
	return []any{map[string]any{
		"ca":     letsEncryptStaging,
		"module": "acme",
	}}
}

func splitHosts(flags []string) ([]string, error) {
	var hosts []string
	for _, flag := range flags {
		if strings.TrimSpace(flag) == "" {
			continue
		}
		hs, err := csv.NewReader(strings.NewReader(flag)).Read()
		if err != nil {
			return nil, fmt.Errorf("invalid host %q: %w", flag, err)
		}
		for _, h := range hs {
			hosts = append(hosts, strings.ToLower(strings.TrimSpace(h)))
		}
	}
	if len(hosts) == 0 {
		return []string{""}, nil
	}
	return hosts, nil
}

func normPrefix(p string) string {
	if strings.Trim(p, "/") == "" {
		return "/"
	}
	return "/" + strings.Trim(p, "/")
}

func hostClass(h string) (class, labels int) {
	if h == "" {
		return 2, 0
	}
	labels = strings.Count(h, ".") + 1
	if strings.Contains(h, "*") {
		return 1, labels
	}
	return 0, labels
}

func tasksUpstream(targets []string) (name, port string, ok bool) {
	if len(targets) == 0 {
		return "", "", false
	}
	for i, t := range targets {
		colon := strings.LastIndex(t, ":")
		if colon <= 0 {
			return "", "", false
		}
		host, p := t[:colon], t[colon+1:]
		if !strings.HasPrefix(host, "tasks.") || p == "" {
			return "", "", false
		}
		if i == 0 {
			name, port = host, p
			continue
		}
		if host != name || p != port {
			return "", "", false
		}
	}
	return name, port, true
}
