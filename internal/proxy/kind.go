package proxy

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/yoho-build/yoho/internal/config"
	"github.com/yoho-build/yoho/internal/proxy/spec"
)

// Kind is which Proxy binary serves a Server.
type Kind string

const (
	// KindKamal is kamal-proxy, the default. An absent yoho.proxy.kind label
	// means this kind, so existing containers keep their config hash.
	KindKamal Kind = "kamal-proxy"
	// KindCaddy is the Caddy Proxy (image caddy:2.11.9-alpine).
	KindCaddy Kind = "caddy"
)

// DefaultCaddyImage is the pinned Caddy image.
const DefaultCaddyImage = "caddy:2.11.9-alpine"

const (
	// CaddyDataVolume holds Caddy certificates across recreation.
	CaddyDataVolume = "yoho-proxy-caddy-data"
	// CaddyConfigVolume is Caddy's own config dir. Yoho does not use autosave;
	// route config lives on the host under <root>/proxy/caddy.
	CaddyConfigVolume = "yoho-proxy-caddy-config"
	// kindLabel is set only on Caddy containers. Kamal containers stay unlabeled.
	kindLabel = "yoho.proxy.kind"
)

// VolumeFor returns the state volume Boot and Upgrade keep for kind.
// Caddy certificates live in the data volume; route JSON is on the host.
func VolumeFor(k Kind) string {
	if k == KindCaddy {
		return CaddyDataVolume
	}
	return Volume
}

// KindOf reports cfg's Proxy kind. Empty means kamal-proxy.
func KindOf(cfg config.ProxyConfig) Kind {
	if Kind(cfg.Kind) == KindCaddy {
		return KindCaddy
	}
	return KindKamal
}

// RouteSpec is one route either driver can deploy. Persisted as spec.Route.
type RouteSpec = spec.Route

var (
	// ErrHealthCheck means a new Caddy target did not answer 2xx before commit.
	ErrHealthCheck = errors.New("proxy health check failed")
	// ErrProxyKindChanged means the live Proxy kind changed under the lock.
	ErrProxyKindChanged = errors.New("proxy kind changed")
	// ErrProxyBusy means a Caddy commit lost the compare-and-swap race repeatedly.
	ErrProxyBusy = errors.New("proxy is busy")
	// ErrProxySwitching means a kind switch fence is held.
	ErrProxySwitching = errors.New("proxy switch is running")
	// ErrProxySwitchLeaseLost means this process no longer holds the switch lease.
	ErrProxySwitchLeaseLost = errors.New("proxy switch lease lost")
	// ErrOnDemandConflict means two on-demand routes disagree on the allow target.
	ErrOnDemandConflict = errors.New("on-demand TLS allow targets differ")
)

// ProxyKindDriftError is a live Proxy whose kind is not the configured one.
// Boot refuses to repair it; the operator switches kinds explicitly.
type ProxyKindDriftError struct {
	Server     string
	Live, Want Kind
}

func (e *ProxyKindDriftError) Error() string {
	live := e.Live
	if live == "" {
		live = KindKamal
	}
	return fmt.Sprintf("proxy kind drift on %s: running %s, configured %s", e.Server, live, e.Want)
}

// Hint is the command that resolves the drift.
func (e *ProxyKindDriftError) Hint() string {
	return "yoho proxy switch --kind " + string(e.Want)
}

// Capabilities describes what a Proxy kind exposes to dashboards and hints.
type Capabilities struct {
	Kind                             Kind
	MetricsRequests, MetricsDuration string
	MetricsInFlight                  string
	MetricsByHost                    bool
	RouteConflictHint                string
}

// CapabilitiesOf returns kind's metric names and the route-conflict hint.
func CapabilitiesOf(k Kind) Capabilities {
	if k == KindCaddy {
		return Capabilities{
			Kind:              KindCaddy,
			MetricsRequests:   "caddy_http_request_duration_seconds_count",
			MetricsDuration:   "caddy_http_request_duration_seconds_bucket",
			MetricsInFlight:   "caddy_http_requests_in_flight",
			MetricsByHost:     true,
			RouteConflictHint: "keep the existing Service name, or phase the rename using a different hostname first; to reuse the hostname, remove the route with `yoho proxy route rm <name>` (traffic is interrupted until the replacement is healthy); never remove another App's route",
		}
	}
	return Capabilities{
		Kind:              KindKamal,
		MetricsRequests:   "kamal_proxy_http_requests_total",
		MetricsDuration:   "kamal_proxy_http_request_duration_seconds_bucket",
		MetricsInFlight:   "kamal_proxy_http_in_flight_requests",
		RouteConflictHint: RouteConflictHint,
	}
}

// Settings is the render-relevant snapshot stored with each Caddy generation
// so a later Remove can re-render without a ProxyConfig.
type Settings struct {
	HTTPPort  int  `json:"http_port"`
	HTTPSPort int  `json:"https_port"`
	Metrics   bool `json:"metrics"`
}

// SettingsFrom snapshots cfg. Nil ports mean the published defaults 80 and 443.
func SettingsFrom(cfg config.ProxyConfig) Settings {
	s := Settings{HTTPPort: 80, HTTPSPort: 443, Metrics: cfg.Metrics}
	if cfg.HTTPPort != nil {
		s.HTTPPort = *cfg.HTTPPort
	}
	if cfg.HTTPSPort != nil {
		s.HTTPSPort = *cfg.HTTPSPort
	}
	return s
}

var routeNameRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]*$`)

func validateRouteName(name string) error {
	if !routeNameRE.MatchString(name) {
		return fmt.Errorf("proxy route name %q must match %s", name, routeNameRE)
	}
	return nil
}

// SpecFor builds a route spec from a Service's x-yoho proxy block. Targets
// are left empty; the caller fills container addresses.
func SpecFor(name string, p config.ServiceProxy) (RouteSpec, error) {
	if err := validateRouteName(name); err != nil {
		return RouteSpec{}, err
	}
	opts, err := ServiceDeployOptions(p)
	if err != nil {
		return RouteSpec{}, err
	}
	return RouteSpec{Name: name, Options: optionsToSpec(opts)}, nil
}

func optionsToSpec(o DeployOptions) spec.Options {
	return spec.Options{
		Hosts: o.Hosts, PathPrefixes: o.PathPrefixes, StripPathPrefix: clonePtr(o.StripPathPrefix),
		HealthPath: o.HealthPath, HealthPort: o.HealthPort, HealthTimeout: o.HealthTimeout,
		TLS: o.TLS, TLSStaging: o.TLSStaging, TLSOnDemandURL: o.TLSOnDemandURL,
		DeployTimeout: o.DeployTimeout, DrainTimeout: o.DrainTimeout, ResponseTimeout: o.ResponseTimeout,
		BufferRequests: clonePtr(o.BufferRequests), BufferResponses: clonePtr(o.BufferResponses),
		MaxRequestBody: clonePtr(o.MaxRequestBody), MaxResponseBody: clonePtr(o.MaxResponseBody),
		BufferMemory: clonePtr(o.BufferMemory),
	}
}

func optionsFromSpec(o spec.Options) DeployOptions {
	return DeployOptions{
		Hosts: o.Hosts, PathPrefixes: o.PathPrefixes, StripPathPrefix: clonePtr(o.StripPathPrefix),
		HealthPath: o.HealthPath, HealthPort: o.HealthPort, HealthTimeout: o.HealthTimeout,
		TLS: o.TLS, TLSStaging: o.TLSStaging, TLSOnDemandURL: o.TLSOnDemandURL,
		DeployTimeout: o.DeployTimeout, DrainTimeout: o.DrainTimeout, ResponseTimeout: o.ResponseTimeout,
		BufferRequests: clonePtr(o.BufferRequests), BufferResponses: clonePtr(o.BufferResponses),
		MaxRequestBody: clonePtr(o.MaxRequestBody), MaxResponseBody: clonePtr(o.MaxResponseBody),
		BufferMemory: clonePtr(o.BufferMemory),
	}
}

// ImageName returns the last path element of image with the tag and digest
// removed (caddy:2.11.9-alpine → caddy, basecamp/kamal-proxy:v0.10.4 → kamal-proxy).
func ImageName(image string) string {
	if i := strings.Index(image, "@"); i >= 0 {
		image = image[:i]
	}
	if i := strings.LastIndex(image, "/"); i >= 0 {
		image = image[i+1:]
	}
	if i := strings.LastIndex(image, ":"); i >= 0 {
		image = image[:i]
	}
	return image
}

// ImageMatchesKind reports whether image's name matches kind. An empty image
// uses the kind's default and matches.
func ImageMatchesKind(image string, k Kind) bool {
	return config.ProxyImageMatches(image, string(k))
}

// curlSeconds formats d as decimal seconds for curl -m (750ms → 0.75).
func curlSeconds(d time.Duration) string {
	if d <= 0 {
		d = 5 * time.Second
	}
	return strings.TrimRight(strings.TrimRight(fmt.Sprintf("%.3f", d.Seconds()), "0"), ".")
}
