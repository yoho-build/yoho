# Caddy as a second Proxy kind

Status: **experimental**. The Caddy Proxy kind and `yoho proxy switch` may change in later releases; both print a warning on use. See [Known risks](#known-risks).

Amends ADR 0004. kamal-proxy stays the default. An operator sets `proxy.kind: caddy` (image `caddy:2.11.9-alpine`) when they want Caddy's config API instead. Issue #117.

## Why Caddy

kamal-proxy is a small, purpose-built cutover proxy and remains the boring default. Caddy is the alternative when an operator wants a widely packaged reverse proxy with the same Yoho route model: longest path prefix wins, one route per host and path, and a path route inherits TLS from the root route on that host. Yoho does not accept a user Caddyfile, plugins, DNS-01, or HTTP/3.

## Kind selection and drift

`proxy.kind` is `kamal-proxy` (empty means this) or `caddy`. A Destination's `proxy.kind` overrides the top-level value. The image's last path element, without the tag, must match the kind. Caddy containers carry `yoho.proxy.kind=caddy`. kamal-proxy containers get no new label, so their `docker run` argv and `yoho.proxy.config` hash do not change. An absent label means kamal-proxy.

Boot, plan, and upgrade refuse a live container of the other kind (`yoho proxy switch --kind`). They do not rename a leftover `yoho-proxy-old` across kinds, and Swarm will not `docker rm` a stale bridge proxy of the other kind. [ADR 0024](0024-no-implicit-proxy-recreate.md) applies to both kinds: `deploy`, `apply`, and `rollback` keep an existing `yoho-proxy` as-is on image or configuration drift unless `--force` is passed.

## Locking

Every Caddy commit is one exclusive `flock` on `<root>/proxy.flock` that compare-and-swaps the generation. kamal `deploy` and `remove` take the same file shared (`flock -s`) and, under that lock, require the kind label to be absent. A kind switch holds the exclusive lock and a fence file; route changes of either kind exit while the fence exists.

## Caddy state

Generations live in `<root>/proxy/caddy/gen/<n>/{state.json,caddy.json}` with `current` a relative symlink. `state.json` stores the render settings (ports, metrics) and the route specs, so a remove without a Yoho file does not reset TLS or metrics. The container runs `caddy run --config /etc/yoho-proxy/current/caddy.json` with no `--resume`. A commit reloads only when `caddy.json` changed. A total, read-only classifier decides from what Caddy serves which generation that is. Only confirmed, mutating actions repair, under the lock: promote a live N+1, re-render an invalid `current` whose state Caddy serves, or reload `current` over a retained older generation. When nothing proves what serves (the admin API does not answer, `current` is missing with no proof, the live config matches no generation), readers fail with a hint and writers fail closed with nothing changed.

### Operator notes: Caddy generation unknown

An error that names "the Caddy generation cannot be identified" means Yoho changed nothing. To recover:

1. Admin API did not answer: wait until `docker exec yoho-proxy curl -fsS localhost:2019/config/` answers, then run `yoho proxy boot`. A Caddy that never answers can be restarted (`docker restart yoho-proxy`); it loads `current` on start.
2. The live config matches no generation (changed outside Yoho): reload the stored one, `docker exec yoho-proxy caddy reload --config /etc/yoho-proxy/current/caddy.json --address localhost:2019`, then retry.
3. `current` is missing and nothing proves the target: link the generation that should serve, `ln -sfn gen/<n> <root>/proxy/caddy/current`, then run `yoho proxy boot`.
4. A stopped Caddy with a newer generation that may have been live ("cannot be repaired safely"): decide which generation should serve, remove the other directory under `<root>/proxy/caddy/gen/` (or link `current` to it), then run `yoho proxy boot`.
5. "proxy is busy" from a read: another Proxy operation or switch held `proxy.flock` for more than 15 seconds. Readers take the lock shared and never read mid-write; retry when it finishes.

Generation numbers only grow. `<root>/proxy/caddy/gen/.next` records the next free number; do not lower it or reuse a number by hand, even after deleting a generation.

## Known risks

**Fail-closed liveness.** Yoho changes the Caddy Proxy only when it can prove which generation serves. When it cannot, every writer (deploy route changes, boot, upgrade, switch) refuses with "the Caddy generation cannot be identified" or "cannot be repaired safely" and changes nothing, and readers fail with the same hint. That trades availability of Yoho's own commands for never serving or deleting the wrong routes: traffic keeps flowing on whatever Caddy serves, but deploys that change routes stop until an operator acts. A held proxy lock makes a read report "proxy is busy" after 15 seconds. Recovery steps are in "Operator notes: Caddy generation unknown" above: wait for the admin API, reload `current`, link `current` to the generation that should serve, or remove the generation that should not, then run `yoho proxy boot`.

**Review.** Crash consistency of the generation store, the boot, and the switch was reviewed adversarially over 10 rounds. Each finding was confirmed in code and closed with a test that failed first. The structure that came out of it: readers hold `flock -s`; every writer's first step under the exclusive lock compares a server-side hash of the snapshot it decided from; generation numbers only grow (`gen/.next`); a boot is one locked section that ends by checking the admin API serves `current`'s marker.

**Remaining windows we know of.**

- Without `mv -T`, relinking `current` removes it before renaming `current.tmp`. A crash between the two leaves `current` missing. A running Caddy proves the target by its live config, and a stopped one by `current.tmp`. With neither, Yoho fails closed (step 3 above).
- A settings generation installed while Caddy runs can be left as an unused complete `gen/<n>` when the reload fails or the process dies before the reload. It is never linked or served, and later numbers skip it. Remove it by hand if wanted.
- Without `flock(1)` on the Server, readers and writers share one `mkdir` lock directory. A process killed with SIGKILL can leave it behind, and then every command waits and fails until it is removed (`rmdir <root>/proxy.lock.d`).
- A reader on a Server where `<root>` does not exist yet reads without a lock, and reports busy if `<root>` appears during the read.
- A change to Caddy's config through its admin API by anything other than Yoho makes the live config match no generation. That is the Unknown case: fail closed until an operator reloads `current`.

## Cutover

Before a Caddy commit, Yoho probes each new target from inside the container (health port or the traffic port, `/up` unless `health_path` is set, 2xx only). After the reload it polls `/reverse_proxy/upstreams` until old addresses are gone or idle, up to `drain_timeout`. A drain timeout is a warning: the new route is already live. Identical target sets (a Swarm VIP re-render) skip the drain. `grace_period` is the largest drain timeout and is never 0.

## Custom domains

The App's allow endpoint stays `?host=` and HTTP 200. Caddy calls `?domain=` and accepts any 2xx, so an ask listener on `127.0.0.1:9180` rewrites the query, sets Host, and maps every non-200 to 403. One on-demand route per Server.

## Switching

`yoho proxy switch --kind` reads kamal-proxy's own `kamal-proxy.state` (or Caddy's `current/state.json`) once, renders from those bytes, and hashes them. `run.sh` re-reads the same file under `flock` and refuses if the hash differs. An unknown kamal-proxy state format is refused. Switching to kamal does not move `kamal-proxy.state`. Yoho reads the retained volume read-only, removes retained routes that the replay will not keep, and lets kamal-proxy write the file. A route with TLS and `tls_redirect` disabled is refused. Switching to Caddy leaves the kamal volume untouched, and rolling back to Caddy does not touch it either.

A switch is verified only when the live route set equals the replayed set, every backend answers the deploy health check (`health_port` when set; for kamal-proxy, a successful `deploy`), and a public probe of each concrete hostname without a health port and without on-demand TLS returns success. A path route that does not strip its prefix, and whose health path is not under that prefix, is not probed publicly; the backend check covers it. Public probes retry for `--verify-timeout` (default 120s). Catch-all and custom-domain routes are not probed through the public listener. `run.sh` holds `proxy.flock` for the whole switch, and the Caddy admin API listens only on localhost inside `yoho-proxy`, so a partial admin reload requires a non-Yoho actor. Switching to kamal replays in an unpublished container on the same volume, then starts the public Proxy.

Both directions, and a boot that creates or recreates the Proxy (either kind), are one journaled operation on the Server. Go uploads a bundle to `<root>/proxy/switch/<id>/` (a boot uses `<root>/proxy/caddy/boot/<id>/`) and starts `run.sh` detached under the exclusive lock. Each step appends `step=<name> phase=begin` with the data its undo needs, then `phase=done`; the run ends with one `result=done|rolled_back|refused|needs_human`. The fence is the first step and is removed last. An EXIT trap, `--resume` and `--abort` run the same `settle.sh`: once `finalize` began it only goes forward (it starts a stopped labelled replacement and checks it answers); before that it goes forward only after `verify` is done and the labelled replacement runs, otherwise it undoes the begun steps in reverse, including restoring Caddy's `current`, and checks the recorded Proxy answers. Before any undo it confirms the recorded Proxy still exists, so recovery never removes the only Proxy. A failed check or undo ends `needs_human` with the fence kept; recovery run twice is a no-op. An operation is finished only with a terminal result, `exited=0` and its fence released; only its own caller then removes its directory, and recovery never does. A matching Proxy that is kept is started, checked and attached under the same lock and fence.

A Caddy boot stages its generation in its own boot directory, never in `gen/`. Under the lock it compares `current`, `state.json` and the container with what Go read; on a change it refuses and Go re-renders on top of the new generation, so a deploy that commits during the `pre-proxy-reboot` Hook is kept and `current` never moves back. The generation is installed through the commit primitive, and a rollback restores the previous `current` before starting the old container.

## Upgrading

ADR 0004 and ADR 0024's kamal-proxy upgrade and no-implicit-recreate rules are unchanged. Caddy upgrade checks the kind before comparing image tags, keeps `yoho-proxy-caddy-data`, and treats HTTP redirects on a TLS host as no answer. Client timeouts (`read_header_timeout`, `idle_timeout`, `request_body_timeout`) are kamal-proxy-only and refused when `proxy.kind` is `caddy`.

## What is implemented

- K1–K5: `Kind`, `RouteSpec`, capabilities, sentinels (`ErrProxyBusy`, `ErrProxyKindChanged`, `ErrProxySwitching`, `ErrHealthCheck`), and the shared lock. kamal argv and the config hash are unchanged.
- C1–C7: Caddy JSON render (golden tests), generation compare-and-swap with the mutation re-applied on every retry, boot, probes (TLS redirects are no answer), drain warning, list, remove, and upgrade.
- S1–S2: `proxy_routes` on the Release, and `yoho proxy switch --kind` with the Server's Proxy config, baseline probes, and a journaled switch and Caddy boot with `--resume` and `--abort` recovery.

