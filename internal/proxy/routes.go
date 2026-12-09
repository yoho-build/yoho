package proxy

import (
	"encoding/csv"
	"fmt"
	"slices"
	"strings"

	"github.com/compose-spec/compose-go/v2/types"
	"github.com/yoho-build/yoho/internal/config"
)

// RouteConflictError describes a hostname/path reservation, not ownership.
// Even an App's own obsolete route reserves its hosts until explicitly removed.
type RouteConflictError struct {
	Desired, Existing, Host, Path string
	// List displays both a catch-all (empty host) and a literal "*" as "*".
	DisplayAmbiguous bool
	// Kind selects the hint. Empty means kamal-proxy.
	Kind Kind
}

func (e *RouteConflictError) Error() string {
	host := e.Host
	if host == "" {
		host = "<catch-all>"
	}
	if e.DisplayAmbiguous {
		return fmt.Sprintf("Proxy route %s cannot verify hostname %q at path %q: existing route %s lists '*' (kamal-proxy displays catch-all and literal '*' identically; either may reserve this hostname). Nothing was changed", e.Desired, host, e.Path, e.Existing)
	}
	return fmt.Sprintf("Proxy route %s cannot reserve hostname %q at path %q: already reserved by different route %s (nothing was changed)", e.Desired, host, e.Path, e.Existing)
}

// RouteConflictHint is deliberately not an automatic cutover: deleting even an
// owned old route stops traffic until its replacement is healthy.
const RouteConflictHint = "keep the existing Service name, or phase the rename using a different hostname first; to reuse the hostname, verify ownership and manually remove only your obsolete route on every affected Server with `docker exec yoho-proxy kamal-proxy remove <verified-owned-old-route>` during a maintenance window (traffic is interrupted until the replacement is healthy); never remove another App's route"

// DesiredRoute models the actual --host and --path-prefix StringSlice flags in
// kamal-proxy v0.10.4: each flag is CSV, and only an empty resulting list is
// normalized to the catch-all host / root path "/". Hosts are NOT lowercased,
// trimmed, or stripped of ports.
func DesiredRoute(name string, hosts, pathPrefixes []string) (Route, error) {
	r := Route{Service: name}
	for _, flag := range hosts {
		if flag == "" { // pflag.readAsCSV special-cases an empty flag
			continue
		}
		hs, err := csv.NewReader(strings.NewReader(flag)).Read()
		if err != nil {
			return Route{}, fmt.Errorf("Proxy route %s: invalid --host value: %w", name, err)
		}
		r.Hosts = append(r.Hosts, hs...)
	}
	if len(r.Hosts) == 0 {
		r.Hosts = []string{""}
	}
	for _, flag := range pathPrefixes {
		if flag == "" {
			continue
		}
		ps, err := csv.NewReader(strings.NewReader(flag)).Read()
		if err != nil {
			return Route{}, fmt.Errorf("Proxy route %s: invalid --path-prefix value: %w", name, err)
		}
		r.PathPrefixes = append(r.PathPrefixes, ps...)
	}
	if len(r.PathPrefixes) == 0 {
		r.PathPrefixes = []string{"/"}
	}
	return r, nil
}

// ProjectRoutes collects only routes the desired Release will actively deploy.
// Defaults/explicit zero use compose-go's GetScale, like both compilers; Swarm
// global Services route even though their retained replica count is zero.
func ProjectRoutes(app, dest string, p *types.Project, ext map[string]config.ServiceExt, runtime string) ([]Route, error) {
	var routes []Route
	names := p.ServiceNames()
	slices.Sort(names)
	for _, name := range names {
		s := p.Services[name]
		pr := ext[name].Proxy
		replicas := s.GetScale()
		mode := "replicated"
		if runtime == "swarm" {
			if s.Deploy != nil && s.Deploy.Mode != "" {
				mode = s.Deploy.Mode
			}
			if replicas < 0 {
				replicas = 1
			}
		}
		if pr == nil || (mode != "global" && (mode != "replicated" || replicas <= 0)) {
			continue
		}
		rt, err := DesiredRoute(app+"-"+dest+"-"+name, pr.Hosts, pr.PathPrefixes)
		if err != nil {
			return nil, err
		}
		rt.TLS = pr.TLSEnabled()
		routes = append(routes, rt)
	}
	if err := CheckRouteConflicts(routes, nil); err != nil {
		return routes, err
	}
	return routes, CheckInheritedTLSOffline(routes)
}

// InheritedTLSHint is the fix for an InheritedTLSError.
const InheritedTLSHint = "nothing was changed: split the hostnames of the path-prefix Service into separate Services (one per TLS setting of their root Service), or give every hostname's root Service the same tls setting"

// InheritedTLSError: a path-prefix route spans hostnames whose root routes
// disagree on TLS. By is set when Route belongs to another App and the
// deploy's route By changes a root route under it.
type InheritedTLSError struct {
	Route, First, Other string
	FirstTLS            bool
	By                  string
}

func (e *InheritedTLSError) Error() string {
	scheme := func(tls bool) string {
		if tls {
			return "TLS"
		}
		return "no TLS"
	}
	msg := fmt.Sprintf("Proxy route %s serves path prefixes on %s (root route: %s) and %s (root route: %s): kamal-proxy applies the first hostname's TLS setting to all of them, so %s would not be served as its root route is", e.Route, e.First, scheme(e.FirstTLS), e.Other, scheme(!e.FirstTLS), e.Other)
	if e.By != "" {
		msg = "deploying Proxy route " + e.By + " changes a root route's TLS: " + msg
	}
	return msg
}

// rootTLSMap is hostname (lowercased) -> TLS of its root route; later routes win.
func rootTLSMap(routes []Route) map[string]bool {
	m := map[string]bool{}
	for _, rt := range routes {
		if !routeServesRoot(rt) {
			continue
		}
		for _, h := range rt.Hosts {
			if h != "" && h != "*" {
				m[strings.ToLower(h)] = rt.TLS
			}
		}
	}
	return m
}

// mixedTLS returns a hostname of path-prefix route rt whose root TLS differs
// from its first hostname's. strict counts a hostname without a root route as
// no TLS; otherwise such a hostname is unknown and skipped.
func mixedTLS(rt Route, m map[string]bool, strict bool) (string, bool, bool) {
	if routeServesRoot(rt) || len(rt.Hosts) < 2 {
		return "", false, false
	}
	first, ok := m[strings.ToLower(rt.Hosts[0])]
	if !ok && !strict {
		return "", false, false
	}
	for _, h := range rt.Hosts[1:] {
		v, ok := m[strings.ToLower(h)]
		if !ok && !strict {
			continue
		}
		if v != first {
			return h, first, true
		}
	}
	return "", false, false
}

// CheckInheritedTLSOffline is CheckInheritedTLS without the Server's routes:
// it judges only hostnames whose root route is among desired (one App's
// routes) and leaves the others to the live check.
func CheckInheritedTLSOffline(desired []Route) error {
	m := rootTLSMap(desired)
	for _, rt := range desired {
		if h, first, bad := mixedTLS(rt, m, false); bad {
			return &InheritedTLSError{Route: rt.Service, First: rt.Hosts[0], Other: h, FirstTLS: first}
		}
	}
	return nil
}

// CheckInheritedTLS mirrors kamal-proxy v0.10.4, where a route without the
// root path "/" takes TLS from the root route of its first hostname. desired
// routes must carry their own TLS setting; existing are the Server's routes
// (List). gone names existing routes the deploy removes; desired routes
// replace their own live versions too. A hostname without a root route counts
// as no TLS. Another App's path-prefix route is refused only when this deploy
// turns it from consistent to mixed.
func CheckInheritedTLS(desired, existing []Route, gone map[string]bool) error {
	replaced := map[string]bool{}
	for _, rt := range desired {
		replaced[rt.Service] = true
	}
	var kept []Route
	for _, rt := range existing {
		if !replaced[rt.Service] && !gone[rt.Service] {
			kept = append(kept, rt)
		}
	}
	after := rootTLSMap(append(slices.Clone(kept), desired...))
	for _, rt := range desired {
		if h, first, bad := mixedTLS(rt, after, true); bad {
			return &InheritedTLSError{Route: rt.Service, First: rt.Hosts[0], Other: h, FirstTLS: first}
		}
	}
	before := rootTLSMap(existing)
	for _, rt := range kept {
		if _, _, bad := mixedTLS(rt, before, true); bad {
			continue // already mixed: not this deploy's doing
		}
		if h, first, bad := mixedTLS(rt, after, true); bad {
			by := ""
			for _, d := range desired {
				if routeServesRoot(d) && (hasHostFold(d, rt.Hosts[0]) || hasHostFold(d, h)) {
					by = d.Service
					break
				}
			}
			if by == "" {
				by = "removal of a root route"
			}
			return &InheritedTLSError{Route: rt.Service, First: rt.Hosts[0], Other: h, FirstTLS: first, By: by}
		}
	}
	return nil
}

func hasHostFold(rt Route, host string) bool {
	for _, h := range rt.Hosts {
		if strings.EqualFold(h, host) {
			return true
		}
	}
	return false
}

func routeServesRoot(rt Route) bool {
	if len(rt.PathPrefixes) == 0 {
		return true
	}
	for _, p := range rt.PathPrefixes {
		if strings.Trim(p, "/") == "" {
			return true
		}
	}
	return false
}

type routeBinding struct{ host, path string }

func routeBindings(rt Route) []routeBinding {
	hs, ps := rt.Hosts, rt.PathPrefixes
	if len(hs) == 0 {
		hs = []string{""}
	}
	if len(ps) == 0 {
		ps = []string{"/"}
	}
	var keys []routeBinding
	for _, host := range hs {
		for _, prefix := range ps {
			keys = append(keys, routeBinding{host, "/" + strings.Trim(prefix, "/")})
		}
	}
	return keys
}

// CheckRouteConflicts mirrors ServiceMap.CheckAvailability and Normalize*
// from basecamp/kamal-proxy v0.10.4, commit ebcd073df7cc3fc5d9c2dc07b1595f14d298ca87
// (internal/server/service_map.go). Only equal literal host + equal normalized
// path-prefix conflict. Catch-all/specific and wildcard/specific coexist;
// request host port stripping is NOT reservation normalization.
// Desired hosts and path prefixes must come from DesiredRoute; existing hosts
// from List are already decoded, with the lossy catch-all display handled
// explicitly below. Same-route updates still need a separate ownership check by
// the caller.
func CheckRouteConflicts(desired, existing []Route) error {
	reserved := map[routeBinding]string{}
	for _, rt := range desired {
		for _, key := range routeBindings(rt) {
			if old, ok := reserved[key]; ok && old != rt.Service {
				return &RouteConflictError{Desired: rt.Service, Existing: old, Host: key.host, Path: key.path}
			}
			reserved[key] = rt.Service
		}
	}
	for _, rt := range existing {
		for _, key := range routeBindings(rt) {
			// Service.Describe (same pinned commit, service.go) replaces
			// empty hosts with "*" in list output. Keep the displayed literal
			// binding AND its possible catch-all binding: losing either could
			// permit a late collision. This ambiguity affects only live List
			// results, never the known raw hosts of desired Releases.
			keys := []routeBinding{key}
			if key.host == "*" {
				keys = append(keys, routeBinding{"", key.path})
			}
			for _, possible := range keys {
				if want, ok := reserved[possible]; ok && want != rt.Service {
					return &RouteConflictError{Desired: want, Existing: rt.Service, Host: possible.host, Path: possible.path, DisplayAmbiguous: key.host == "*"}
				}
			}
		}
	}
	return nil
}
