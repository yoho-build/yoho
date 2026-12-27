package proxy

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/yoho-build/yoho/internal/proxy/spec"
)

// kamalStatePath is kamal-proxy v0.10.4's persisted route file, inside the
// yoho-proxy-config volume. A switch reads these exact bytes once.
const kamalStatePath = stateDir + "/kamal-proxy.state"

// ParseKamalState maps that file onto route specs. Unknown fields, a rollout,
// a pause, or a policy Caddy cannot replay are refused. drain_timeout is not
// stored; the documented 30s default does not change routing.
func ParseKamalState(raw []byte) ([]RouteSpec, error) {
	if len(bytes.TrimSpace(raw)) == 0 {
		raw = []byte("[]")
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var rows []kamalPersisted
	if err := dec.Decode(&rows); err != nil {
		return nil, fmt.Errorf("kamal-proxy state: %w", err)
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		if err == nil {
			return nil, fmt.Errorf("kamal-proxy state: trailing data")
		}
		return nil, fmt.Errorf("kamal-proxy state: %w", err)
	}
	out := make([]RouteSpec, 0, len(rows))
	for _, row := range rows {
		rt, err := row.spec()
		if err != nil {
			return nil, err
		}
		out = append(out, rt)
	}
	out = clearInheritedTLS(out)
	if err := CheckCaddy(Settings{HTTPPort: 80, HTTPSPort: 443}, out); err != nil {
		return nil, err
	}
	return out, nil
}

// parseRetainedRoutes reads only the name, hosts and path prefixes. A route
// that will be removed is not rendered, so a custom certificate or any other
// option Caddy cannot express does not refuse the switch.
func parseRetainedRoutes(raw []byte) ([]RouteSpec, error) {
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil, nil
	}
	var rows []struct {
		Name    string `json:"name"`
		Options struct {
			Hosts []string `json:"hosts"`
			Paths []string `json:"path_prefixes"`
		} `json:"options"`
	}
	if err := json.Unmarshal(raw, &rows); err != nil {
		return nil, fmt.Errorf("kamal-proxy state: %w", err)
	}
	out := make([]RouteSpec, 0, len(rows))
	for _, row := range rows {
		if row.Name == "" {
			return nil, fmt.Errorf("kamal-proxy state: a route has no name")
		}
		out = append(out, RouteSpec{Name: row.Name, Options: spec.Options{Hosts: row.Options.Hosts, PathPrefixes: row.Options.Paths}})
	}
	return out, nil
}

// KamalStateDigest is the sha256 of the bytes ParseKamalState just read.

// clearInheritedTLS leaves a path route's own TLS false when a root route on
// the same host already carries it. Effective TLS still comes from that root.
func clearInheritedTLS(routes []RouteSpec) []RouteSpec {
	root := map[string]bool{}
	for _, rt := range routes {
		if !routeIsRoot(rt) || !(rt.Options.TLS || rt.Options.TLSStaging || rt.Options.TLSOnDemandURL != "") {
			continue
		}
		if len(rt.Options.Hosts) == 0 {
			root[""] = true
			continue
		}
		for _, h := range rt.Options.Hosts {
			root[strings.ToLower(h)] = true
		}
	}
	for i, rt := range routes {
		if routeIsRoot(rt) {
			continue
		}
		covered := len(rt.Options.Hosts) == 0 && root[""]
		for _, h := range rt.Options.Hosts {
			if root[strings.ToLower(h)] {
				covered = true
			}
		}
		if covered {
			routes[i].Options.TLS = false
		}
	}
	return routes
}

func routeIsRoot(rt RouteSpec) bool {
	if len(rt.Options.PathPrefixes) == 0 {
		return true
	}
	for _, p := range rt.Options.PathPrefixes {
		if p == "" || p == "/" {
			return true
		}
	}
	return false
}
func KamalStateDigest(raw []byte) string {
	if len(bytes.TrimSpace(raw)) == 0 {
		raw = []byte("[]")
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

type kamalPersisted struct {
	Name              string          `json:"name"`
	Options           kamalOptions    `json:"options"`
	TargetOptions     kamalTargetOpts `json:"target_options"`
	ActiveTargets     []string        `json:"active_targets"`
	ActiveReaders     []string        `json:"active_readers"`
	RolloutTargets    []string        `json:"rollout_targets"`
	RolloutReaders    []string        `json:"rollout_readers"`
	RolloutController json.RawMessage `json:"rollout_controller"`
	Pause             kamalPause      `json:"pause_controller"`
}

type kamalOptions struct {
	Hosts          []string `json:"hosts"`
	PathPrefixes   []string `json:"path_prefixes"`
	TLSEnabled     bool     `json:"tls_enabled"`
	TLSCert        string   `json:"tls_certificate_path"`
	TLSKey         string   `json:"tls_private_key_path"`
	TLSOnDemand    string   `json:"tls_on_demand_url"`
	TLSRedirect    bool     `json:"tls_redirect"`
	TLSPolicy      string   `json:"tls_policy"`
	Canonical      string   `json:"canonical_host"`
	ACMEDirectory  string   `json:"acme_directory"`
	ACMECache      string   `json:"acme_cache_path"`
	ErrorPage      string   `json:"error_page_path"`
	StripPrefix    bool     `json:"strip_prefix"`
	WriterAffinity int64    `json:"writer_affinity_timeout"`
	ReadWebsockets bool     `json:"read_targets_accept_websockets"`
	ExcludeMetrics any      `json:"exclude_metrics_paths"`
	ClientIPHeader string   `json:"client_ip_header"`
}

type kamalTargetOpts struct {
	Health           kamalHealth `json:"health_check_config"`
	ResponseTimeout  int64       `json:"response_timeout"`
	BufferRequests   bool        `json:"buffer_requests"`
	BufferResponses  bool        `json:"buffer_responses"`
	MaxMemory        int64       `json:"max_memory_buffer_size"`
	MaxRequestBody   int64       `json:"max_request_body_size"`
	MaxResponseBody  int64       `json:"max_response_body_size"`
	LogRequest       any         `json:"log_request_headers"`
	LogResponse      any         `json:"log_response_headers"`
	ForwardHeaders   bool        `json:"forward_headers"`
	ScopeCookiePaths bool        `json:"scope_cookie_paths"`
}

type kamalHealth struct {
	Path     string `json:"path"`
	Port     int    `json:"port"`
	Interval int64  `json:"interval"`
	Timeout  int64  `json:"timeout"`
	Host     string `json:"host"`
}

type kamalPause struct {
	State   int    `json:"state"`
	Message string `json:"stop_message"`
	Fail    int64  `json:"fail_after"`
}

func (row kamalPersisted) spec() (RouteSpec, error) {
	if row.Name == "" {
		return RouteSpec{}, fmt.Errorf("kamal-proxy state: a route has no name")
	}
	if len(bytes.TrimSpace(row.RolloutController)) > 0 && string(bytes.TrimSpace(row.RolloutController)) != "null" {
		return RouteSpec{}, fmt.Errorf("kamal-proxy state: %s has a rollout; finish or clear it before switching", row.Name)
	}
	if len(row.RolloutTargets) > 0 || len(row.RolloutReaders) > 0 {
		return RouteSpec{}, fmt.Errorf("kamal-proxy state: %s has a rollout; finish or clear it before switching", row.Name)
	}
	if row.Pause.State != 0 {
		return RouteSpec{}, fmt.Errorf("kamal-proxy state: %s is paused; resume it before switching", row.Name)
	}
	if row.Options.ACMEDirectory != "" && row.Options.ACMEDirectory != letsEncryptStaging {
		return RouteSpec{}, fmt.Errorf("kamal-proxy state: %s uses acme directory %s", row.Name, row.Options.ACMEDirectory)
	}
	if len(row.ActiveReaders) > 0 || row.Options.ReadWebsockets || row.Options.TLSCert != "" || row.Options.TLSKey != "" || row.Options.Canonical != "" || row.Options.ErrorPage != "" || row.Options.ClientIPHeader != "" || row.Options.ExcludeMetrics != nil || row.TargetOptions.Health.Host != "" || row.TargetOptions.LogRequest != nil || row.TargetOptions.LogResponse != nil || row.TargetOptions.ScopeCookiePaths {
		return RouteSpec{}, fmt.Errorf("kamal-proxy state: %s uses an option Caddy cannot express", row.Name)
	}
	if row.Options.TLSPolicy != "" && row.Options.TLSPolicy != "tls12" {
		return RouteSpec{}, fmt.Errorf("kamal-proxy state: %s uses tls policy %s", row.Name, row.Options.TLSPolicy)
	}
	if row.Options.TLSEnabled && !row.Options.TLSRedirect {
		return RouteSpec{}, fmt.Errorf("kamal-proxy state: %s has TLS with tls_redirect disabled; Yoho always redirects a TLS host to HTTPS, so turn tls_redirect on or drop TLS before switching", row.Name)
	}
	strip := row.Options.StripPrefix
	opt := spec.Options{
		Hosts:          row.Options.Hosts,
		PathPrefixes:   row.Options.PathPrefixes,
		TLS:            row.Options.TLSEnabled,
		TLSOnDemandURL: row.Options.TLSOnDemand,
		HealthPath:     row.TargetOptions.Health.Path,
		HealthPort:     row.TargetOptions.Health.Port,
		DrainTimeout:   30 * time.Second,
		TLSStaging:     row.Options.ACMEDirectory == letsEncryptStaging,
	}
	opt.StripPathPrefix = &strip
	if row.TargetOptions.Health.Timeout > 0 && row.TargetOptions.Health.Timeout != int64(5*time.Second) {
		opt.HealthTimeout = time.Duration(row.TargetOptions.Health.Timeout)
	}
	if row.TargetOptions.ResponseTimeout > 0 && row.TargetOptions.ResponseTimeout != int64(30*time.Second) {
		opt.ResponseTimeout = time.Duration(row.TargetOptions.ResponseTimeout)
	}
	if row.TargetOptions.BufferRequests {
		t := true
		opt.BufferRequests = &t
	}
	if row.TargetOptions.BufferResponses {
		t := true
		opt.BufferResponses = &t
	}
	if row.TargetOptions.MaxMemory > 0 && row.TargetOptions.MaxMemory != 1048576 {
		n := row.TargetOptions.MaxMemory
		opt.BufferMemory = &n
	}
	if row.TargetOptions.MaxRequestBody > 0 {
		n := row.TargetOptions.MaxRequestBody
		opt.MaxRequestBody = &n
	}
	if row.TargetOptions.MaxResponseBody > 0 {
		n := row.TargetOptions.MaxResponseBody
		opt.MaxResponseBody = &n
	}
	return RouteSpec{Name: row.Name, Targets: append([]string(nil), row.ActiveTargets...), Options: opt}, nil
}
