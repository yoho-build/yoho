// Package spec is the persisted Proxy route model shared by Releases and
// both Proxy kinds. It stays a leaf (stdlib only) so release can record
// routes without importing the proxy drivers.
package spec

import "time"

// Options is the json-tagged form of a route's deploy options.
// Durations marshal as nanoseconds.
type Options struct {
	Hosts           []string      `json:"hosts,omitempty"`
	PathPrefixes    []string      `json:"path_prefixes,omitempty"`
	StripPathPrefix *bool         `json:"strip_path_prefix,omitempty"`
	HealthPath      string        `json:"health_path,omitempty"`
	HealthPort      int           `json:"health_port,omitempty"`
	HealthTimeout   time.Duration `json:"health_timeout,omitempty"`
	TLS             bool          `json:"tls,omitempty"`
	TLSStaging      bool          `json:"tls_staging,omitempty"`
	TLSOnDemandURL  string        `json:"tls_on_demand_url,omitempty"`
	DeployTimeout   time.Duration `json:"deploy_timeout,omitempty"`
	DrainTimeout    time.Duration `json:"drain_timeout,omitempty"`
	ResponseTimeout time.Duration `json:"response_timeout,omitempty"`
	BufferRequests  *bool         `json:"buffer_requests,omitempty"`
	BufferResponses *bool         `json:"buffer_responses,omitempty"`
	MaxRequestBody  *int64        `json:"max_request_body,omitempty"`
	MaxResponseBody *int64        `json:"max_response_body,omitempty"`
	BufferMemory    *int64        `json:"buffer_memory,omitempty"`
}

// Route is one Proxy route. Targets is empty in a Release record and filled
// from the live Proxy when a kind switch rebuilds the route.
type Route struct {
	Name    string   `json:"name"`
	Targets []string `json:"targets,omitempty"`
	Options Options  `json:"options"`
}
