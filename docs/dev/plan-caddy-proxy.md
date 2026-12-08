# Plan: Caddy as a second Proxy kind (issue #117)

Status: draft for review. Source: GitHub issue #117. This plan improves the issue design with the
real coupling map of the code and fixes the gaps found while mapping it. One PR.

## Goal

An operator can set `proxy.kind: caddy` (image `caddy:2.11.9-alpine`) on a Server instead of
kamal-proxy. kamal-proxy stays the default, and its behavior does not change: the kamal driver
produces byte-identical argv to the current code, and every existing test passes unchanged except
for import moves. With either kind, these must work the same: zero-downtime Cutover (Compose and
Swarm), TLS, on-demand TLS, Tunnel, `yoho plan`, `yoho proxy upgrade`, `yoho proxy status`,
dashboards and the Gate.

Out of scope: user Caddyfiles or raw Caddy JSON, plugins, DNS-01 and wildcard certificates, HTTP/3
by default.

## Decisions (changes to the issue design, with reasons)

D1. **One route model for both kinds.** Yoho's route model stays as it is today. Routing picks the
longest matching path prefix on a host. A host/path pair belongs to one route
(`CheckRouteConflicts`). A path route inherits TLS from the root route on the same host
(`CheckInheritedTLS`). The Caddy renderer implements this model; Caddy does not define it. So
`internal/proxy/routes.go`, `deploy/owner.go`, `swarm/routes.go`, `cli/preview.go` and
`composefile/check.go` need no change in meaning, only neutral wording. Reason: there is one
semantics to test, no per-kind rule tables for conflicts, and the Gate's longest-prefix logic
(`gate/policy.go`) stays correct for both kinds.

D2. **The rendered config is persisted on the Server, and Caddy boots from it.** The issue design
(`POST /load`, no `--resume`) would leave Caddy empty after a Server reboot or a container restart.
Every route would then be down until the next deploy. Instead:
- `<root>/proxy/caddy/routes/<route>.json`: one neutral `RouteSpec` per route (route name, hosts,
  path prefixes, strip, TLS, staging, on-demand URL, targets, timeouts, buffering). This is Yoho's
  source of truth.
- `<root>/proxy/caddy/caddy.json`: the full rendered config. It is bind-mounted read-only at
  `/etc/yoho-proxy` and passed as `caddy run --config /etc/yoho-proxy/caddy.json`.
- Change protocol, all under `proxy.flock`: read the route files, apply the change in memory,
  render, write `caddy.next.json`, and run
  `docker exec yoho-proxy caddy reload --config /etc/yoho-proxy/caddy.next.json --force`. If the
  reload succeeds, `mv caddy.next.json caddy.json`, then write or remove the route file. If it
  fails, delete `caddy.next.json` and change nothing. Caddy rolls back a failed load on its own.
  So the file on disk is always the config that is live.

D3. **The admin API is on the container's loopback (`localhost:2019`, Caddy's default).** It is not
on a unix socket and not on the `yoho` network. Loopback inside the `yoho-proxy` network namespace
cannot be reached from App containers, and `admin.origins` is set to
`["localhost:2019", "127.0.0.1:2019"]`. Loads use `caddy reload` (D2), so busybox `wget` never has
to POST over a unix socket, which was the open risk in the issue. Reads use
`docker exec yoho-proxy curl -fsS http://localhost:2019/<path>`.

D4. **HTTPS is explicit, not automatic magic.**
- Set `automatic_https.disable_redirects: true` on all servers.
- The renderer writes two servers:
  - `http`, listening on `:80`. It serves every route of a host with TLS off (Tunnel and
    `tls: false`), the catch-all, and an explicit 308 redirect route for each TLS host.
  - `https`, listening on `:443`. It serves the TLS routes only.
- Hosts that are only on the `:80` server never get certificates or redirects. This removes the
  redirect-loop risk behind cloudflared that the issue named as the largest risk.
- If `https_port` is 0, the `https` server is not rendered, and `config check` refuses `tls: true`.

D5. **Kind is enforced, not only documented.**
- Today "all Apps on one Server must agree" is only a schema description. No code checks it.
- The fix: the Proxy container gets the label `yoho.proxy.kind=<kind>`.
- `BootWith` with a kind different from the live container refuses with
  `ProxyKindDriftError{Live, Want}` and the hint `yoho proxy switch --kind <want>`.
- `yoho plan` shows the drift as a blocking change.
- An absent container boots the wanted kind.

D6. **Every Caddy mutation takes `proxy.flock`.** Today `Deploy`, `Remove` and `List` take no lock,
which is safe only because kamal-proxy serializes inside the daemon. A read-modify-write of route
files does not serialize. The kamal path stays unlocked, so its behavior does not change.

D7. **The Cutover health gate for Caddy runs in Yoho, inside `yoho-proxy`.**
- Probe each new target (`<container-name>:<port>`, a unique name and never the Service alias) with
  `docker exec yoho-proxy curl -fsS -o /dev/null -m <health_timeout> http://<target><health_path>`.
- Repeat until every target passes or `deploy_timeout` ends (default 30s, same as kamal).
- Then reload with the new targets.
- Then drain: poll `GET /reverse_proxy/upstreams` until every old target is gone or has
  `num_requests == 0`, or until `drain_timeout` ends (default 30s).
- Rendered values: `grace_period` = the largest `drain_timeout` on the Server; `stream_close_delay`
  = `drain_timeout`; `lb_try_duration: 5s` with retries for dial errors only.
- Contract on failure:
  - If the probe fails, return `proxy.ErrHealthCheck` before any change, so `proxySwitchFailed`
    records "retained" or "absent" and removes the new containers, as with kamal.
  - If the reload fails, return the error with the route unchanged.

D8. **Swarm.** Targets stay as today: `<stack>_<svc>:<port>` (VIP), or `tasks.<stack>_<svc>:<port>`
when `strict_drain` is set.
- For `tasks.` targets, the Caddy renderer uses dynamic `a` upstreams (`name: tasks.<stack>_<svc>`,
  `port`, `refresh: 1s`), so a task set change needs no re-render. This replaces the issue's
  "re-render on each task set change".
- VIP targets are static upstreams.
- The health probe from D7 runs against the target.

D9. **Upgrade and version parsing.** `VersionLabel` and `CompareImages` accept Caddy tags
`2.11.9-alpine` and `v2.11.9`: strip the `-<variant>` suffix before semver. `yoho proxy upgrade`
on Caddy:
- recreates `yoho-proxy` with the same `/data` volume `yoho-proxy-caddy-data` and the same
  bind-mounted `caddy.json`, so certificates and routes survive;
- verifies with `DiffRoutes` (against the route files) and `probeRoutes`, as kamal does.
An upgrade across kinds is refused (use `proxy switch`).

D10. **Metrics.**
- Caddy has `metrics.per_host: true`. A third server, `metrics`, listens on `:9188` and has one
  `metrics` handler. Its port is published as `127.0.0.1:9188:9188` only when `proxy.metrics` is
  set, as today.
- Routes carry the route name through a `vars` handler, so the dashboard can group traffic by
  route. Caddy's metric labels are `server`, `handler`, `code`, `method`, and `host` with per_host.
  A Yoho route name is not one of these labels.
- So `dash/traffic.go` maps by `host`. For path-prefix routes that share one host, traffic goes to
  the root route, and `yoho ui` shows the note "per-path split needs kamal-proxy".
- The metric names are `caddy_http_requests_total`, `caddy_http_request_duration_seconds_bucket`
  and `caddy_http_requests_in_flight`. They live in the driver capability table.

## Code design

### `internal/proxy` — driver split

```go
// Kind names a Proxy engine.
type Kind string
const (
    KindKamal Kind = "kamal-proxy" // default
    KindCaddy Kind = "caddy"
)

// RouteSpec is the engine-neutral desired state of one route.
type RouteSpec struct {
    Name    string        `json:"name"`    // app-dest-svc
    Targets []string      `json:"targets"` // host:port, or tasks.x:port (Swarm strict_drain)
    Options DeployOptions `json:"options"` // existing struct, gets json tags
}

type Driver interface {
    Kind() Kind
    Boot(ctx context.Context, host remote.Host, cfg config.ProxyConfig, out io.Writer, opts BootOptions) error
    NeedsBoot(ctx context.Context, host remote.Host, cfg config.ProxyConfig) (bool, string, error)
    List(ctx context.Context, host remote.Host) ([]Route, error)
    Deploy(ctx context.Context, host remote.Host, spec RouteSpec) error // health-gated switch + drain
    Remove(ctx context.Context, host remote.Host, route string) error
    StatusText(ctx context.Context, host remote.Host) (string, error) // human `proxy status` body
    Capabilities() Capabilities
}

type Capabilities struct {
    Buffering          bool   // max_response_body, memory
    PerPathMetrics     bool
    PerRouteOnDemandTLS bool  // false for Caddy: one global ask URL
    MetricsRequests, MetricsDuration, MetricsInFlight, MetricsRouteLabel string
    RouteConflictHint  string
}

func For(cfg config.ProxyConfig) Driver // by cfg.Kind (default kamal)
func KindOf(cfg config.ProxyConfig) Kind
```

- The kamal driver is `kamal.go`: today's `proxy.go` bodies moved in.
  - `Deploy(spec)` joins `spec.Targets` with `,`, which is today's `target` string.
  - `DeployArgs`, `ParseRoutes` and the kamal argv stay as package-level funcs, so the existing
    tests keep passing.
- The package-level `proxy.Boot`, `BootWith`, `NeedsBoot`, `List`, `Deploy` and `Remove` become thin
  wrappers that take `cfg` and dispatch through `For(cfg)`.
  - Call sites that have no cfg today (`List`, `Remove` in `deploy/remove.go`, `cleanup.go`,
    `backup/restore_isolation.go`, `cli/roles.go`, `cli/tunnel_route.go`) dispatch on the **live**
    container. `LiveDriver(ctx, host)` reads the `yoho.proxy.kind` label. A missing label means
    kamal-proxy, because existing Servers have no label.
  - Reads and removals must work on whatever is running, whatever the Yoho file says.
- The Caddy driver files:
  - `caddy.go`: Boot, run args, lock, reload, and the probe and drain scripts.
  - `caddy_render.go`: a pure func `Render(cfg config.ProxyConfig, specs []RouteSpec) ([]byte, error)`
    that returns deterministic JSON with sorted keys and sorted routes.
  - `caddy_state.go`: reads and writes the route files through `remote.Host`.
- Caddy run args:
  - `--name yoho-proxy --network yoho --restart unless-stopped`
  - `--volume yoho-proxy-caddy-data:/data --volume yoho-proxy-caddy-config:/config`
  - `--volume <root>/proxy/caddy:/etc/yoho-proxy:ro`, plus the log-opt and publish rules exactly as
    for kamal
  - `--label yoho.proxy.config=<hash> --label yoho.proxy.kind=caddy`
  - image, then `caddy run --config /etc/yoho-proxy/caddy.json`
  - `BootWith` writes an empty-routes `caddy.json` first if it is missing.
- Config hash: for kamal, the run-args hash stays exactly as today, so no existing Server reboots
  on upgrade. For Caddy, the hash covers the run args, which include the kind.
- Route order in `Render`: inside each server, sort routes by
  1. a specific host before the catch-all (`""`);
  2. a longer path prefix before a shorter one;
  3. the route name, to break ties.
  - Path prefix matching uses `path` matchers `/p` and `/p/*`. `strip_path_prefix` becomes a
    `rewrite` with `strip_path_prefix`.
  - For a wildcard host `*.x`, use the host matcher `*.x`, and sort it after exact hosts.
- On-demand TLS: `tls.automation.on_demand.permission` is `{"module":"http","endpoint":<allow URL>}`.
  - The `https` server's automation policy for those routes has `on_demand: true`.
  - Two different allow URLs on one Server give `ErrOnDemandConflict` at render time.
  - `config check` finds the same conflict within one App, offline.
- `tls_staging`: a separate automation policy with
  `issuers: [{module: acme, ca: https://acme-staging-v02.api.letsencrypt.org/directory}]` and
  `subjects` = the staging hosts.
- Mapping of the other keys:
  - `response_timeout` becomes `transport.response_header_timeout`.
  - `buffering.requests` and `buffering.responses` become `request_buffers` and `response_buffers`.
    Enabled means 1 MiB, or `max_request_body` if that is set.
  - `max_request_body` becomes a `request_body` handler with `max_size`.
  - `max_response_body` and `memory` are refused by `config check` when the kind is Caddy.
- Access logs: `logging.logs.default` writes JSON to stdout. `docker logs yoho-proxy` keeps working,
  and output still goes through the redactor on the CLI side.

### Leaks to move behind the driver (exact sites)

- `internal/cli/proxy_upgrade.go:159-161`: the raw `kamal-proxy list` becomes `Driver.StatusText`.
  The upgrade path gets `HealthPaths` as today, plus a kind guard.
- `internal/deploy/cutover.go:620-685`: `switchProxied` builds a `RouteSpec` and calls
  `proxy.Deploy(ctx, host, cfg, spec)`. `proxySwitchFailed` is unchanged; it uses `List` through the
  live driver. The cutover gets `ProxyConfig` from `plan.Deploy`; if it is not there, add the field
  `Proxy config.ProxyConfig` to `plan.Deploy`, filled from `a.proxyConfig()`.
- `internal/swarm/swarm.go:830-864`: same as the cutover. `521-561` already boots through `BootWith`,
  which now dispatches.
- `internal/deploy/diff.go:314-323`: `NeedsBoot` dispatches. Kind drift shows as a blocking change.
- `internal/proxy/routes.go:34` `RouteConflictHint` becomes the hint from the capability table. The
  Caddy hint is `yoho proxy routes remove <route>`, or the App's own `yoho remove`.
  - If no such command exists, the hint names the route file path.
  - Add `yoho proxy route rm <name>` (driver `Remove`). This gives both kinds a neutral command
    instead of raw docker exec.
- `internal/proxy/upgrade.go` catch-all `*`: `probeHost` already skips `""` and `"*"`. Caddy `List`
  returns the catch-all as `""`, so nothing changes.
- `internal/dash/traffic.go:71-95`: the metric names and the grep prefix come from the capability
  table. The grouping key is `service` for kamal and `host` for Caddy (D10).
- `internal/cli/doctor.go:1104-1176`: the Proxy check reports the kind, compares images within one
  kind, and reports kind drift.
- `internal/gate/policy.go`: the policy carries `ProxyKind`. A scoped deploy cannot change it.
  - With Caddy, `custom_domains` is refused unless the operator granted that route, because the ask
    URL is Server-global.
  - `buffering.max_response_body` and `memory` are refused.
- Help text in `internal/cli/root.go:389` and `internal/cli/swarm.go:129` says "the Proxy
  (kamal-proxy or Caddy)".
- `internal/composefile/check.go:241-245`: hints from the capability table.

### Config (`internal/config/types.go`, `validate.go`)

- `ProxyConfig.Kind string` with json `kind,omitempty` and an enum
  `kamal-proxy,caddy` in the jsonschema description.
- `Destination.Proxy.Kind` overrides it in `cli/deploy.go:proxyConfig()`.
- `proxy.Image(cfg)` defaults by kind. `config check` refuses an image whose repository does not
  match the kind: kamal must contain `kamal-proxy`, and caddy must contain `caddy`. A custom
  registry mirror is allowed if the last path element matches.
- The capability refusals (buffering, on-demand conflict, `tls: true` with `https_port: 0`) are
  checked in `config.Validate` or `composefile` check against the kind.
- `docs/site/public/schema/` is generated; regenerate it with the existing generator. Find the
  `go generate` or make target; do not edit it by hand.

### `yoho proxy switch --kind caddy|kamal-proxy` (new file `internal/cli/proxy_switch.go`)

For each Server, under `proxy.flock`:

1. `List` the live routes.
2. Build `RouteSpec`s for all routes of all Apps:
   - from the live driver: `Route` plus the stored options; and
   - kamal `list --json` has no options, so after a switch every App must run `yoho deploy` once.
     The switch therefore carries over routes, hosts, path prefixes, TLS and targets only, with
     default health, timeouts and buffering, and the command lists the Apps that need a redeploy
     to restore their options.
   - kamal→caddy reads kamal `list --json`. caddy→kamal reads the route files, which have full
     options.
3. Pull the new image.
4. Rename `yoho-proxy` to `yoho-proxy-old` and stop it.
5. Boot the new kind, with the routes rendered into it before the start.
6. Verify with `DiffRoutes` and `probeRoutes`, as the upgrade does.
7. On failure, remove the new container, rename the old one back and start it. Volumes of both
   kinds are kept.
8. Print how many hosts with TLS will request certificates, a warning about the Let's Encrypt
   limit of 50 per registered domain per week, and `--dry-run` output.

The rename-swap reuses the code that `BootWith` already uses (`proxy.go:209-240`).

## Tests

Unit (no Docker):
- Kamal parity: the existing `proxy_test.go`, `upgrade_test.go`, `routes_test.go`, deploy and swarm
  fakes pass with no change to the asserted argv.
- `caddy_render_test.go` uses golden JSON in `internal/proxy/testdata/caddy/*.json` and covers:
  - order (exact host, wildcard, catch-all, longest prefix);
  - per-route TLS off: on `:80` only, no redirect;
  - TLS on: on `:443` with a redirect on `:80`;
  - a staging policy;
  - on-demand, and two different allow URLs giving an error;
  - strip prefix;
  - `response_timeout` and buffering;
  - Swarm dynamic upstreams;
  - `https_port: 0`;
  - metrics server on and off;
  - deterministic output (render twice and compare the bytes).
- `caddy_test.go` uses a fake `remote.Host` and covers:
  - the reload protocol: next, reload, mv; and on a failed reload, no mv and no route-file write;
  - the lock is taken;
  - probe failure leaves the route unchanged and returns `ErrHealthCheck`;
  - drain polling;
  - `List` from the route files.
- `kind_test.go`: `KindOf`, image default and match, drift error, `LiveDriver` label parsing (no
  label means kamal).
- Config check refusals, and the Gate refusals with the Caddy kind.
- `VersionLabel` and `CompareImages` with `2.11.9-alpine`.

E2E (`YOHO_E2E=1`, new `internal/proxy/caddy_e2e_test.go`, local Docker, runs both kinds as subtests):
- Boot, deploy route A, and curl through `:80` with a Host header.
- Cutover under load: run `hey`-like goroutines during three redeploys. Zero non-2xx.
- `docker restart yoho-proxy` restores the routes (the D2 reboot case).
- `proxy upgrade`, then the `/data` volume and the routes are kept.
- `proxy switch` there and back, and rollback when the new image is invalid.
- Tunnel-style route (TLS off): `:80` returns 200, not 308.

CI: add `proxy_kind: [kamal-proxy, caddy]` to the `compose` and `swarm` jobs in
`.github/workflows/integration.yml`, pre-pull `caddy:2.11.9-alpine`, and template `__PROXY_KIND__`
into `test/integration/app`.

Gates: `go build ./... && go vet ./... && go test ./...`, then
`YOHO_E2E=1 go test ./internal/proxy/ -run E2E` if local Docker is available.

## Docs

- `docs/adr/0024-caddy-second-proxy.md`: amends ADR 0004, including its "Upgrading" part. It
  carries the "Why Caddy" text from the issue and D1–D10 in short.
- `GLOSSARY.md`: the Proxy definition becomes "kamal-proxy (default) or Caddy".
- `docs/site/configuration.md`: `proxy.kind` and the capability table.
- `docs/site/zero-downtime.md`: the Caddy cutover. `docs/site/custom-domains.md`: the global ask URL
  on Caddy.
- The Kamal migration page states that kamal-proxy stays the default.
- `docs/releases/next.md`: an entry. Create the file if it does not exist, following
  `docs/releases/README.md`.
- `docs/decisions.md`: one line per D-decision that is not in the ADR.

## Must not touch

- `go.mod` and `go.sum`: no new dependencies.
- Any Server resource outside `<root>/...`, `yoho-*` containers and volumes, and the `yoho` network.
- No `docker compose down -v`.
- Do not change kamal argv or the kamal config hash.

## Open risks (verify in E2E, not from memory)

1. Verified 2026-12-08 against `caddy:2.11.9-alpine`: `docs/dev/caddy-ref/sample.Caddyfile` adapts
   to `docs/dev/caddy-ref/sample.adapted.json`. Use that file as the field-name reference:
   - durations are integer nanoseconds;
   - `apps.http.metrics.per_host`;
   - `servers.<n>.automatic_https.disable_redirects`;
   - `reverse_proxy.dynamic_upstreams {source: a, name, port (string), refresh}`;
   - `load_balancing.try_duration`;
   - `tls.automation.on_demand.permission {module: http, endpoint}`.
   The image ships both `curl` and busybox `wget`; use `curl` for admin reads and health probes.
   The E2E still runs `caddy validate` on each rendered golden file.
2. `caddy reload` from inside the container uses the admin address in the loaded config.
   `--address localhost:2019` may be needed.
3. `/reverse_proxy/upstreams` may drop a removed upstream at once, before its in-flight requests
   end. In that case the drain falls back to `grace_period`, and the E2E under load must still show
   zero 5xx.
4. `caddy:2.11.9-alpine` exists (pulled 2026-12-08, `caddy version` v2.11.9).
