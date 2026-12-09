# Plan: Caddy as a second Proxy kind (issue #117)

Status: shipped as **experimental** (the Caddy Proxy kind and `yoho proxy switch` warn on use; see
ADR 0024, Known risks). v2.1 was ready to implement (after the Astra v2 re-check). It has been reviewed by OAI Astra (gpt-6.2-astra, session
`01a256ab-60d8-7271-ae2a-38babff9a2fd`) and agy (gemini-4-neon-xhigh). The review log at the end
records what was accepted and what was rejected, with evidence. One PR.

## Goal

An operator sets `proxy.kind: caddy` (image `caddy:2.11.9-alpine`) on a Server instead of
kamal-proxy. kamal-proxy stays the default, and **its behavior does not change**. That means:
- the same `docker run` argv;
- the same `yoho.proxy.config` hash, so no existing Server reboots on upgrade;
- the same `kamal-proxy deploy/remove/list` argv.

The only change on the kamal path is the shared lock wrapper in K3. With either kind, these must
work: zero-downtime Cutover (Compose and Swarm), TLS, on-demand TLS (custom domains), Tunnel,
`yoho plan`, `yoho proxy upgrade`, `yoho proxy status`, dashboards and the Gate.

Out of scope: user Caddyfiles or raw Caddy JSON, plugins, DNS-01 and wildcard certificates, and
HTTP/3.

## Verified Caddy facts (caddy:2.11.9-alpine, tested 2026-12-08 in Docker)

- `docs/dev/caddy-ref/sample.Caddyfile` adapts to `docs/dev/caddy-ref/sample.adapted.json`. That
  file is the **field-name reference**. Durations are integer nanoseconds. It covers:
  - `apps.http.grace_period`, `apps.http.metrics.per_host`;
  - `servers.<n>.automatic_https.disable_redirects`;
  - `reverse_proxy.dynamic_upstreams {source:"a", name, port:"<string>", refresh}`;
  - `load_balancing.try_duration`, `request_buffers`, `stream_close_delay`,
    `transport.response_header_timeout`;
  - `request_body.max_size`, `rewrite.strip_path_prefix`;
  - `tls.automation.on_demand.permission {module:"http", endpoint}`;
  - policies `{subjects, issuers:[{module:"acme", ca}], on_demand}`.
- The image has `curl` and busybox `wget`. busybox `wget localhost:2019` fails, because it tries
  `::1`. **Always use `curl`** inside the container.
- `caddy reload --config <file> --address localhost:2019` **returns at once** (0s) while a 10s
  request is in flight. That request finishes with 200 on the old config.
- During that time, `GET /reverse_proxy/upstreams` **keeps the removed upstream with
  `num_requests: 1`** until the request ends, and only then drops it. So "absent or
  `num_requests == 0`" really does mean drained.
- With no matching route, Caddy answers **200 with an empty body**. kamal-proxy answers 404. Every
  listener therefore needs an explicit final 404 route.
- Test note: container DNS names did not resolve on this Mac's Docker. Use IPs in local
  experiments. The E2E uses names and runs where DNS works (CI and the QA Server).

## Decisions

### Shared model

**K1. One route model for both kinds.** Yoho's route model stays as it is today:
- the longest path prefix wins on a host;
- each host/path pair belongs to one route (`CheckRouteConflicts`);
- a path route inherits TLS from the root route on the same host (`CheckInheritedTLS`; kamal
  refuses `tls` on non-root routes, `proxy.go:556-567`).

The Caddy renderer implements this model. So `routes.go`, `deploy/owner.go`, `swarm/routes.go`,
`cli/preview.go` and `composefile/check.go` keep their meaning; only the wording becomes neutral.
The Gate's longest-prefix logic stays correct.

**K2. Selecting the kind.**
- `ProxyConfig.Kind` has json `kind`, values `kamal-proxy` (default when empty) and `caddy`.
- `Destination.Proxy.Kind` overrides it in `cli/deploy.go:proxyConfig()`.
- `proxy.Image(cfg)` defaults by kind (`DefaultImage`, `DefaultCaddyImage = "caddy:2.11.9-alpine"`).
- `config check` refuses an image whose last path element (without the tag) does not match the
  kind: `kamal-proxy` or `caddy`.
- Kind values live in `internal/proxy` (`Kind`, `KindKamal`, `KindCaddy`, `KindOf(cfg)`).
  `internal/config` holds only the string.

**K3. Locking.** `proxyLockScript` holds `flock` only for the life of one remote `sh -s`. A lock
can therefore never span work done locally in Go (agy). The rules:
- **Every Caddy commit is one locked remote script** that does compare-and-swap (C2).
- **Lifecycle operations** (`BootWith` recreate, `Upgrade`, `proxy switch`) run their
  container-changing steps inside one locked remote script for each step. They re-check the kind
  under the lock (K5). Steps that need Go between them use the same CAS generation check.
- **kamal `Deploy` and `Remove`** are wrapped in `flock -s` (shared) on the same `proxy.flock`, so
  a kind switch, which holds the exclusive lock, cannot interleave with them. Shared holders do not
  block each other. The mkdir fallback stays exclusive.
  - The argv inside does not change. `DeployArgs` and its tests are unchanged. Tests that assert
    the full script text are updated for the wrapper.
  - Before running the argv, the wrapper checks the live kind label under the lock: it must be
    absent (kamal). Otherwise it exits 76, which maps to `ErrProxyKindChanged`, with the hint
    "the Proxy on <server> is now <kind>; run the deploy again".
- `flock -w` stays 120s. The Caddy commit holds the lock only for the reload, which returns at
  once (verified).

**K4. Kind label and detection.**
- Caddy containers get `--label yoho.proxy.kind=caddy`.
- kamal containers get **no new label**, so the argv and hash stay the same. An absent label means
  kamal-proxy.
- `liveKindScript` is shared by all scripts:
  `docker container inspect -f '{{index .Config.Labels "yoho.proxy.kind"}}' yoho-proxy`.
- Dispatch:
  - Code paths that have a `ProxyConfig` dispatch by **cfg**: deploy and cutover through
    `plan.Deploy.Proxy`, which already exists; Swarm; boot; upgrade.
  - Code paths without one (`deploy/remove.go`, `cleanup.go`, `backup/restore_isolation.go`,
    `cli/roles.go`, `cli/tunnel_route.go`, the `proxy route rm` command) dispatch by the **live**
    kind. The kind is read **inside the same remote script** that does the work, so no extra round
    trip is added.
  - `proxy.List(ctx, host)` keeps its signature. Its script prints a one-line header
    `kind=<k>` and then the payload. kamal prints `kamal-proxy list --json`. Caddy prints
    `current/state.json` after reconcile (C3).
  - `ParseRoutes` gets the payload after the header. Fakes in tests that emit the old output (no
    header) still parse as kamal.

**K5. Kind drift is refused, never repaired silently.**
- `BootWith` re-inspects **under the lock**, so it sees both the `yoho.proxy.config` and the
  `yoho.proxy.kind` labels.
- If a live container has another kind, `BootWith` fails with `ProxyKindDriftError{Server, Live,
  Want}` and the hint `yoho proxy switch --kind <want>`. This also covers a leftover
  `yoho-proxy-old` of the other kind: `BootWith`'s crash-recovery rename does not run across kinds.
- `NeedsBoot` and `yoho plan` show drift as a blocking change.
- `swarm.removeStaleBridge` (`swarm.go:516-548`) checks the kind before `docker rm -f yoho-proxy`.
  It refuses on drift instead of deleting.
- `Upgrade` checks the kind **before** `CompareImages`.

### Caddy driver

**C1. Persistent, atomic generations.**

Layout (owned by Yoho, under `<root>/proxy/caddy/`):
```
gen/<n>/state.json    {"generation":n, "settings":{...}, "routes":[RouteSpec...]}
gen/<n>/caddy.json    Render(settings, routes)
current -> gen/<n>    relative symlink
```
- `<n>` is zero-padded to 10 digits.
- `settings` is the snapshot of the render-relevant `ProxyConfig`: `http_port`, `https_port`
  (published or not), `metrics`, and Server-wide derived values. `Remove` and other callers
  without a cfg render from these stored settings, so they never reset metrics or TLS (agy #10).
- The container mounts `<root>/proxy/caddy:/etc/yoho-proxy:ro` and runs
  `caddy run --config /etc/yoho-proxy/current/caddy.json`.
- Caddy is started without `--resume`, so autosave is never used.

**C2. Commit protocol (CAS).**
1. Read: one remote script reads the live kind and `current` (n and `state.json`).
2. Compute and render the new state in Go.
3. Stage: `WriteFile` both files to `gen/.stage-<rand>/`.
4. Commit: one locked remote script does the following.
   1. Check that the live kind is caddy. Otherwise exit 76.
   2. Reconcile (C3).
   3. If `current` no longer points at gen n, remove the stage and exit 75 (conflict).
   4. Remove every `gen/<m>` with m > n. These are uncommitted leftovers; C3 has already promoted
      the one that matches the live config. Then `mv -T` the stage to a **fresh** `gen/<n+1>`, and
      fail if that destination exists.
   5. If `caddy.json` is byte-identical to `gen/<n>/caddy.json`, skip the reload. Otherwise run
      `docker exec yoho-proxy caddy reload --config /etc/yoho-proxy/gen/<n+1>/caddy.json --address localhost:2019`.
      Do not pass `--force`.
   6. If the reload fails, `rm -rf gen/<n+1>` and exit 77 with Caddy's error on stderr.
   7. Commit the symlink: `ln -sfn gen/<n+1> current.tmp`. Then, if `mv -T` is supported (GNU
      coreutils and busybox both have it; probe once with `mv --help 2>&1 | grep -q -- -T`), run
      `mv -fT current.tmp current`, which is atomic. Otherwise run
      `rm -f current && mv current.tmp current`. That leaves a tiny window, but it is still under
      the lock, and C3 repairs a missing `current` by taking the newest gen whose caddy.json equals
      the live config.
   8. Prune generations older than n-4.
5. On exit 75, the Go side retries from step 1, up to 5 times with jitter, then returns
   `ErrProxyBusy`.

**C3. Reconcile.** This runs under the lock at the start of every Caddy commit and inside the
`List` script.
- Fetch `curl -fsS localhost:2019/config/` and compare its canonical form with
  `current/caddy.json`. The canonical form is produced in Go, so the script returns both blobs.
  The script returns the raw live config and the `current` and `gen/<n+1>` files, and Go decides
  what to do.
- The decision is split in two. `classifyCurrent` is pure, read-only and total. Its answer is
  one of Ok, PromoteNext, Rerender, Reload, RefuseNewerKept or Unknown (with a reason), and
  `Live`, the state proved to serve. No input that leaves the serving generation unproved maps
  to Ok or to the stored state.
  - Running Caddy: the admin API did not answer or returned no valid object → Unknown
    (transient). `current` missing (gen -1) → Unknown. Live equals `current` → Ok (Unknown if
    `state.json` is unreadable). Live equals N+1 → PromoteNext (Unknown if N+1's `state.json`
    is unreadable). `current/caddy.json` invalid and live equals the render of `current`'s
    `state.json` → Rerender. Live equals a retained older generation → Reload. Anything else,
    including a live config that matches no generation → Unknown.
  - Stopped Caddy (no live config; it loads `current` on start): `current` missing → Unknown.
    Any newer `gen/<n>`, partial or complete → RefuseNewerKept, unless it is the only one,
    N+1, complete, and `gen/.pending` proves a locked commit staged it → PromoteNext (roll
    forward, as the commit path does). Otherwise a valid `current` → Ok, an invalid one →
    Rerender.
  - Running Caddy with an invalid `current` whose live config matches a retained older
    generation → Rerender, with that older generation's state as the proved live one.
  - The snapshot is atomic per generation: the script resolves `current` once (readlink to
    `n`) and reads every file from `gen/<n>/`; writers compare-and-swap on that `n`. Every
    `gen/<n>` entry is listed, partial or complete, with `ls` whose exit status is kept (no
    pipeline); a listing error is Unknown.
- Readers and writers are serialized structurally, not per window. Every snapshot or candidate
  read (`List`, dry runs, preflights, `repairCurrent`, the commit path) holds `flock -s` on
  `proxy.flock` for its whole read, waiting at most `readLockWait` (15s); a timeout prints
  `lock=busy` and is a transient Unknown (`ErrProxyBusy`). Readers never wait on the switch
  fence; they report it. Writers keep the exclusive lock. The read script hashes its own output
  on the Server (`digest=<sha256>`), and every writer's first step under the exclusive lock runs
  the same read body again and compares the hash (`snapshotCAS`, exit 75 on any change). The
  classifier is a pure function of those bytes, so an equal hash is the same classification under
  the lock: every decision made before the lock is advisory, and a stale one is re-read and
  re-decided. The hash is taken on the Server because the transport trims output.
- Generation numbers are never reused. `gen/.next` is a high-water mark written under the
  exclusive lock by every writer that allocates (commit, settings install, offline rerender, the
  boot `genInstall` step, the first install). A new generation takes `max(current+1, every
  gen+1, .next)`; a rollback deletes its directory but never lowers `.next`. The boot `run.sh`
  refuses when `.next` moved past its planned number.
- Boot is one critical section under the exclusive lock. Go repairs the generation until it
  classifies Ok (separate locked transactions; the classifier cannot run in shell). The boot's
  own locked section then opens with the snapshot CAS against that Ok snapshot, so it is
  equivalent to classifying under the lock, and any writer in between sends the boot back to
  the repair. The section runs to the end without releasing the lock: the keep path is one
  script (CAS, settings generation, `docker start` when stopped, readiness on `current`'s
  marker, a final `curl /id/<marker>`), and the recreate path is the journaled `run.sh` whose
  `check` step is the CAS and whose `verify` step checks the marker. A stopped container is
  never proof of what serves; the check runs after the start.
- Everything numbered is written from the CAS-checked snapshot. Go allocates the number
  (`allocGen`: above current, every `gen/<n>` and `gen/.next`) and writes `state.json` with it;
  the locked script refuses with a conflict when its own allocation differs, and Go retries.
  That is the simpler of the two options (no placeholder rewriting in shell). The marker is a
  hash of the rendered config, which has no generation number in it. The first install does
  the same: Go reads `gen/.next` and the script refuses another number.
- A running Caddy may serve any newer complete generation, not only the newest: a later writer
  can leave a partial one above it. The classifier promotes the newest newer generation whose
  config is live (`classification.Target`); a partial generation never matches.
- Boot repairs generations before any container decision, whether or not the container exists.
  An absent container is classified like a stopped one, so a `.pending`-proved N+1 is rolled
  forward and a partial or unproved newer generation refuses; boot never starts from N and
  never deletes N+1. An interrupted first install leaves only `gen/<10 digits>.tmp` staging
  directories; the first install removes those, under the lock, and does not count them as
  generations.
- `repairCurrent` applies the decision under the lock and re-checks there (current's generation
  and the raw live config, or "still stopped" and the pending proof); a change in between is a
  conflict and it classifies again, at most `caddyRetries` times. A transient Unknown is
  classified again every `OpTiming.AdminPoll` for up to `OpTiming.AdminWait`. Any other
  Unknown, RefuseNewerKept, or a transient Unknown that outlasts the wait fails closed with
  nothing changed and the recovery hint (ADR 0024, "Caddy generation unknown"). A missing
  `current` is first relinked under the lock, only to the generation proved by the live config,
  by the target left in `current.tmp` (the non-atomic symlink fallback), or by being the only
  generation, and never when any generation is newer than the proved one. An empty first
  generation is installed only with no Proxy container and an empty `gen/`. Every mutating entry
  point classifies before any early success return (`Upgrade`'s no-change path included).
- Only confirmed, mutating actions repair: boot, upgrade (after its confirmation), the commit
  path (every commit repairs to Ok first), a real switch after the prompt and every Server's
  preflight, and the deploy steps that change routes (`proxy.RepairCurrent` before `List`).
  `List`, dry runs, every preflight, `SourceSpecs` and `SwitchFinished` only classify. On
  Unknown or RefuseNewerKept they return an error with the recovery hint, never an empty or a
  stored route list. `List` returns only `Live`'s routes. `SwitchFinished` treats any pending
  repair as not finished. A preflight reports a needed repair and a dry run prints it.
  `Status` reports container facts only and makes no claim about routes.
- `TestEveryCallerOverEveryClassifierInput` runs every caller over every input (current valid,
  empty, malformed, missing, gen -1; live matches current, N+1, neither, admin down; running or
  stopped; newer generation or not) on a recording fake Server.
- A **stopped** container makes `List` return an error, which `Upgrade` treats as "blind". An
  **absent** container makes `List` return nil, as kamal does today (`proxy.go:380-383`).

**C4. Rendering** is a pure function: `Render(settings, routes) ([]byte, error)`, deterministic,
with sorted keys and sorted routes. See also `sample.adapted.json`.
- **Entries.** Each RouteSpec expands to one entry per host × prefix.
  - Hosts are split on commas exactly like `DesiredRoute`, trimmed and lowercased.
  - The catch-all is `""`. A literal `*` is a single-label wildcard, never the catch-all (S2).
  - Prefixes come from `NormalizedPathPrefixes`. Empty means `/`.
- **Effective TLS.**
  - The TLS of an entry is the TLS of the **root route on that host**. This is K1, case-insensitive,
    the same as `rootTLSMap` in `routes.go`.
  - If the host has no root route, the entry uses its own spec's TLS.
  - A catch-all spec with on-demand TLS counts as TLS.
- **Servers:**
  - `http` (container `:80`, **always**: Tunnel-only Servers with `http_port: 0` still get
    cloudflared traffic on `yoho-proxy:80`, see `docs/site/cloudflare-tunnel.md`; `http_port` only
    controls the Docker publish). It serves the entries whose effective TLS is off.
    For each TLS host it has a 308 redirect `{http.request.host}{http.request.uri}` to https,
    which also covers its path entries. If there is a TLS catch-all (custom domains), it has a 308
    catch-all redirect at the end. Otherwise it ends with a 404 fallback.
  - `https` (container `:443`, when some entry has TLS on; `https_port` only controls the publish,
    and TLS with `https_port: 0` is refused). It serves the
    TLS-effective entries, then a 404 fallback.
  - `metrics` (`:9188`, when `settings.metrics`). It has one `metrics` handler.
  - `ask` (`127.0.0.1:9180`, only when on-demand TLS is used, see C7).
- On all servers:
  - `automatic_https.disable_redirects: true`;
  - `logs: {}` on `http` and `https`, so access logs are on (agy #17);
  - `logging.logs.default` writes JSON to stdout.
- **Trust.** The `http` server has `trusted_proxies: {source: static, ranges: [192.168.0.0/16, 172.16.0.0/12, 10.0.0.0/8, 127.0.0.1/8, fd00::/8, ::1]}`. The JSON provisioner does not accept the Caddyfile token `private_ranges`.
  `X-Forwarded-Proto`, `X-Forwarded-For` and `X-Forwarded-Host` from cloudflared and private LBs
  pass through, as kamal-proxy forwards them on non-TLS routes. This avoids the HTTPS
  redirect-loop and CSRF failures behind a Tunnel (agy #5). The `https` server trusts no one.
- **Order inside a server.** Entries sort by:
  1. host class: exact, then wildcard (more labels first), then catch-all;
  2. longer prefix first;
  3. route name.
  - Each entry is one **flat** top-level Caddy route with `terminal: true`. There is no nested
    host subroute (agy #12: a request that falls out of a nested subroute would get an empty
    200).
  - The matcher is `{host:[h]}` (omitted for the catch-all), plus `{path:["/p","/p/*"]}` for
    `/p` (omitted for `/`).
  - Handlers: `rewrite {strip_path_prefix:"/p"}` when stripping is on and `p` is not `/`. Then
    `request_body {max_size}` when `max_request_body > 0`. Then `reverse_proxy`.
- **`reverse_proxy` per spec:**
  - `upstreams [{dial}]`. For Swarm `tasks.` targets, `dynamic_upstreams {source:"a", name,
    port, refresh: 1s}`.
  - `load_balancing.try_duration: 5s`. Retries stay at Caddy's default: dial errors and
    idempotent requests only.
  - `transport {protocol:"http", response_header_timeout}`: `response_timeout`, or **30s when it is
    omitted** (agy #18, Yoho's documented default).
  - `stream_close_delay` = `drain_timeout`, or 30s.
  - Buffering:
    - `requests: true` gives `request_buffers` = `memory` or 1 MiB. `responses: true` gives
      `response_buffers` = `memory` or 1 MiB.
    - Caddy buffers up to N bytes in RAM and then streams, so memory stays bounded.
    - `max_request_body` maps **only** to `request_body.max_size`. 0 or unset means no limit, so
      there is no handler.
    - `max_response_body` is refused by Render and by `config check` (agy #11).
- **`apps.http.grace_period`** = the largest `drain_timeout` across routes, default 30s. It is
  never 0, because 0 means wait forever.
- **`metrics.per_host: true`** when `settings.metrics`.
- **TLS automation:**
  1. Explicit-subject policies come first: one per issuer group. Staging hosts get the
     `{module:acme, ca:<LE staging>}` issuer; production hosts use the default.
  2. If there is on-demand TLS, add **one** final subjectless policy with `on_demand: true`. It
     uses the staging issuer only if that on-demand spec sets `tls_staging`.
  - Explicit hosts never fall through to it, because their own policies come first (agy #3).
- **Refusals, as typed errors:**
  - a wildcard host with TLS on (it needs DNS-01, which is out of scope);
  - two on-demand specs with different allow targets (`ErrOnDemandConflict`);
  - `max_response_body`;
  - a case-insensitive duplicate host/path between two specs (a conflict);
  - TLS with `https_port: 0`.

**C5. Cutover health gate (Compose and Swarm), run by Yoho:**
- `DeployRoute` probes each new target before it commits:
  `docker exec yoho-proxy curl -s -o /dev/null -w '%{http_code}' -m <sec> http://<addr><path>`.
  - `<addr>` is the unique container name with `health_port`, or with the traffic port when
    `health_port` is unset (the same for Swarm targets).
  - `<path>` is `health_path`, or `/up` when unset (Yoho's documented default).
  - `<sec>` is `health_timeout` in decimal seconds (`0.75`), or 5 when unset (kamal's default).
- Only **2xx** passes. Probe every second until all targets pass, or until `deploy_timeout` ends
  (default 30s).
- If it fails, return `ErrHealthCheck`, a new sentinel, before any commit.
  `deploy/cutover.go:proxySwitchFailed` stays as it is. It calls `List`, which is live-consistent
  (C3), sees the old targets, and records "retained".
- Commit (C2).
- **Drain.** Poll `curl -fsS localhost:2019/reverse_proxy/upstreams` every 250ms. Every old
  address that is not in the new target set must be absent, or have `num_requests == 0`. Stop
  waiting at `drain_timeout` (default 30s).
  - If the old and new target sets are the same (Swarm VIP, or a re-render that does not change
    this route), there is no drain.
  - Verified: a removed upstream stays listed with its live count until its last request ends.
- A drain that times out is a warning, not a failure. The new route is live, and stopping the old
  containers goes on as in kamal's drain timeout.

**C6. Boot and upgrade.**
- `BootWith` creating or recreating the Proxy, of either kind, is a journaled operation (the S2
  engine, `internal/proxy/journal.go`; shared runner in `internal/proxy/boot_op.go`), fence id
  `boot-<hex>`, directory `<root>/proxy/caddy/boot/<hex>/`:
  1. A leftover `boot-` fence is settled first (`recover.sh resume`); a switch fence refuses with
     `ErrProxySwitching`. Settling never removes the crashed operation's directory. An empty initial generation is staged in `caddy/boot/init-<id>/` and
     moved into `gen/` under the lock only when `current` is missing.
  2. Go reads `current`, its `state.json` and the live container once. When the args label
     matches and the settings are unchanged, the settings go through the normal CAS commit and the
     container is kept: one script under the lock and the fence (exit 78) checks it is still the
     container Go read (ID, args label, kind; otherwise Go looks again), starts it when stopped,
     waits until it answers, and joins only the scoped networks it is missing, then verifies
     membership. Otherwise Go renders the next generation from those bytes with the
     new settings (agy #10) and uploads it, with the scripts, to the boot directory. Nothing is
     written under `gen/` before the lock.
  3. The pull and the `pre-proxy-reboot` Hook run once, outside the lock. Deploys may commit
     during the Hook.
  4. `run.sh` under the exclusive lock: `fence`, `check` (container ID, kind, args label,
     `current` and the `state.json` sha must equal what Go read, and a running Caddy must serve
     that generation's marker, since a deploy may have reloaded the next generation and died before
     moving `current`. When the live generation cannot be identified (admin API silent, or no
     marker) and a generation newer than `current` exists, the boot refuses with
     `note=live-unknown` and keeps it; with no newer generation it goes ahead, which repairs a dead
     Proxy. A mismatch records
     `note=conflict`, ends `refused`, and Go re-reads and re-renders), `clear_old`, `stop_old`,
     `rename_old`, `install` (CAS on the observed `current`, copy into `gen/<N+1>`, atomic symlink;
     records the previous `current`), `run_new` (`--pull=never`), `networks`, `ready` (admin
     `/id/<marker>` serves the installed generation, up to 30s), `verify` (network membership and
     marker), `finalize` (remove `yoho-proxy-old`).
  5. Any failure before `verify` is done undoes in reverse: remove our new container, restore
     `current` to the recorded generation and delete only our generation (sha-checked), rename and
     start the recorded container, check it is ready on the old marker.
  6. Only the boot's own caller removes its directory, under the lock, and only when the operation
     is finished (a terminal result, `exited=0`, and a fence that no longer names it). A refusal
     before any mutation is finished, so its caller removes the directory and looks again.
  - Boot never rewinds `current`: `install` refuses unless `current` is the generation Go read,
    and rollback restores only the link it replaced.
  - kamal-proxy uses the same operation without `install`: `fence`, `check` (container ID, no kind
    label, args label, a leftover `-old` is kamal), `clear_old`, `stop_old`, `rename_old`,
    `run_new`, `networks`, `ready` (`kamal-proxy list`), `verify`, `finalize`. A scoped network
    that cannot be joined rolls back to the recorded kamal-proxy. A first boot has no `stop_old`,
    `rename_old` or `finalize`; its rollback removes only its own container. Journaled boots need
    `flock` and `setsid` on the Server, as `proxy switch` does.
- The Caddy run args:
  - `--name yoho-proxy --network yoho --restart unless-stopped`
  - `--volume yoho-proxy-caddy-data:/data --volume yoho-proxy-caddy-config:/config`
  - `--volume <root>/proxy/caddy:/etc/yoho-proxy:ro`
  - the same log-opt and publish rules as kamal (80, 443, `127.0.0.1:9188` when `metrics`)
  - `--label yoho.proxy.config=<hash of these args> --label yoho.proxy.kind=caddy`
  - `<image> caddy run --config /etc/yoho-proxy/current/caddy.json`
- `proxy.Volume` stays for kamal. `VolumeFor(kind)` returns the volume per kind. Update
  `upgrade.go:257` and `cli/proxy_upgrade.go:103`, which hardcode it today.
- Upgrade verification for Caddy:
  - the **live** `GET /config/` equals `current/caddy.json` (canonical);
  - probes: non-TLS hosts through `:80`, as today. TLS hosts through the published HTTPS port with
    `curl -k --resolve <host>:<https>:<addr>`, where `<addr>` uses the same bind-address selection as
    today's HTTP probe (`upgrade.go:416`), not a hardcoded `127.0.0.1`. `-k` is needed because staging and
    not-yet-issued certificates must still prove routing;
  - `CompareProbes` treats 301, 302, 307 and 308 on a TLS host as **no answer** (Astra P2,
    agy #9);
  - if `https_port` is 0, TLS routes are verified by the live-config check only, and the output
    says so.
- Versions: `parseVersion` already accepts `2.11.9-alpine` and `v2.11.9`. **Do not strip
  suffixes** (agy #16: that breaks `-rc1`). Only add tests for the Caddy tags.
- `StatusInfo` gains `Kind` and `WantKind`, and `Summary()` reports drift as drift, not as a
  downgrade.

**C7. Custom domains keep Yoho's contract.** kamal calls the allow endpoint with
`?host=<hostname>`. The endpoint may be a path relative to the Service, the timeout is 2s, and
only 200 allows (`docs/site/custom-domains.md`, `types.go:565-572`). Caddy calls `?domain=` and
needs an absolute URL. The bridge:
- Permission: `{module:"http", endpoint:"http://127.0.0.1:9180/allow"}`.
- The `ask` server listens on `127.0.0.1:9180` (container loopback, never published) and has one
  route.
- That route has a `rewrite` with `uri: "<allow path>?host={http.request.uri.query.domain}"` and
  `headers.request.set.Host = ["{http.request.uri.query.domain}"]`.
- Then `reverse_proxy`, either to the spec's upstreams (relative allow path), or to the absolute
  URL's host:port. Use a TLS transport for https, and keep the absolute URL's own path and query
  plus `host=`.
- It uses `response_header_timeout: 2s`.
- **Every non-200 becomes a denial (Astra v2 P1).** Caddy 2.11.9 accepts any 2xx
  (`caddytls/ondemand.go`). So the `reverse_proxy` gets
  `handle_response: [{match:{status_code:[200]}, routes:[{handle:[{handler:"static_response",status_code:200}]}]},
  {routes:[{handle:[{handler:"static_response",status_code:403}]}]}]`.
  A golden test covers it, and the E2E checks that a 204 from the endpoint denies.
- One on-demand spec per Server (C4 refusal). This matches kamal in practice: only the catch-all
  route receives unknown hosts.

### Switching kinds

**S1. Full policy is recorded in the Release.**
- **Persisted types live in a leaf package (Astra v2 P1: `proxy` imports `release`).** Use
  `internal/proxy/spec`, which imports only stdlib and `internal/config`. It holds `spec.Route`
  (Name, Targets, Options) and `spec.Options`, the json-tagged persisted form of `DeployOptions`.
  `proxy.RouteSpec` is a type alias of `spec.Route`, and `proxy` has the conversions to and from
  `DeployOptions`. `release` imports `spec`, never `proxy`.
- Every deploy, of either kind, records `ProxyRoutes map[string]spec.Route` in the Release
  record (`internal/release/release.go`, json `proxy_routes,omitempty`). The key is the Service,
  and `Targets` is left empty.
- Compose: `deploy` writes it. Swarm: the same, from `stackPlan`.
- Rollback writes the rolled-back Release's own value.

**S2. `yoho proxy switch --kind caddy|kamal-proxy [--dry-run] [--yes] [--resume] [--abort]`** (`internal/cli/proxy_switch.go`).
`yoho proxy switch` reads the live Proxy's own state once. For kamal-proxy that is `kamal-proxy.state` in the `yoho-proxy-config` volume; for Caddy it is `current/state.json`. The same bytes are rendered and hashed. `run.sh` re-reads that file under the lock and refuses on any change. An unknown kamal-proxy state format is refused. No state file is moved. A switch to kamal reads the retained volume read-only (`docker run --entrypoint cat` on a read-only mount; absence is `test -e`), removes retained routes that are not in the replay or whose hosts or path prefixes differ, then replays. A remove of a name that is already absent is an explicit check, not `|| true`. A switch to Caddy does not touch the kamal volume, and neither does a rollback to Caddy. A TLS route with `tls_redirect` disabled is refused.

Verification is the same for both kinds. The live route set must equal the replay set (Caddy: the admin config matches the staged generation; kamal-proxy: the sorted `list --json` names). Every route's backend is health-checked the way a deploy checks it: Caddy curls the target, on `health_port` when that is set; kamal-proxy's own `deploy` must succeed. A public listener probe runs only for a concrete hostname that is not an on-demand or catch-all route and that has no `health_port`. HTTP and HTTPS probes retry until `--verify-timeout` (default 120s, every 2s). That window is part of the CLI deadline.
For each Server, Go reads the live state once (kind, container, routes, retained kamal state,
Caddy `current`), prints the plan (routes, certificates to request, the Let's Encrypt limit of 50
per registered domain per week; `--dry-run` stops here; without `--yes`, confirm in a terminal;
with `--json` and no `--yes`, refuse), runs the `pre-proxy-reboot` Hook, uploads a bundle to
`<root>/proxy/switch/<id>/` and starts it detached (`setsid nohup sh start.sh`, which runs
`flock -w 120 <root>/proxy.flock sh run.sh`). Go only polls the journal.

**Journal.** `run.sh` appends to `<dir>/journal`, one line per event:
`step=<name> phase=begin [undo data]`, `step=<name> phase=done [data]`, `note=conflict|fence-held|drift`
and one terminal `result=done|rolled_back|refused|needs_human [reason=...]`. `start.sh` appends
`exited=<rc>` once `run.sh` and the recovery its trap ran have exited. `run.sh` exits 0 once the
operation is settled (any terminal result, fence released) and non-zero otherwise. An operation is
finished only with a terminal result, `exited=0` and a fence that no longer names it; anything
else (for example a run killed after it wrote `done` but before it removed the fence) keeps the
directory and `recover.sh`, and the caller asks for `yoho proxy switch --resume`. Every step is idempotent and records what its undo needs before it acts. Every wait
(lock, readiness tries and interval, probe window and interval, journal poll, boot deadline) is an
explicit `OpTiming` baked into the bundle; production uses `DefaultOpTiming`.

**Steps, kamal-proxy to Caddy:** `fence` (create `<root>/proxy/switching` with the id, time, kinds
and op; refuse with `note=fence-held` if it exists), `check` (the live kind, the sha of the source
state, the retained state, the image, the observed Caddy `current`), `baseline` (probes through the
old Proxy), `install` (the generation, through the commit primitive with CAS on `current`),
`stop_old`, `rename_old`, `run_new` (labelled `yoho.proxy.switch=<id>`), `networks`, `ready`
(admin `/id/<marker>`), `verify` (probes against the baseline, live config equals the generation,
network membership), `finalize` (remove `yoho-proxy-old`, then the fence).

**Steps, Caddy to kamal-proxy:** `fence`, `check`, `baseline`, `temp_run` (an unpublished
`yoho-proxy-switch-<id>` on the kamal volume), `temp_networks`, `temp_ready`, `replay` (remove
retained routes that the replay will not keep, then `kamal-proxy deploy` each spec, health-gated,
bypassing the fence through `fenceOwner=<id>`), `temp_rm`, `stop_old`, `rename_old`, `run_new`,
`networks`, `ready`, `verify` (the kamal state equals the replay, probes, compare), `finalize`.

**Recovery.** An EXIT trap, `yoho proxy switch --resume` and `--abort` all run one `settle.sh`
under the lock, after checking that the fence still names the operation. The first recovery records
`direction=forward|backward` (forward once `result=done` or `finalize` appears anywhere in the
journal) before it acts, and every later recovery follows that record, so a later `needs_human`
or a stopped container never reverses it. A malformed `current/caddy.json` with a valid
`state.json` is rendered again through the commit path (`reconcileRerender`), not reloaded; a
next generation that matches live is promoted first. A terminal result whose fence
is still held (run.sh died between the two) releases the fence only after the Proxy it left (the
labelled replacement after `done`, the recorded one after `rolled_back`) is running and answering;
otherwise `needs_human`. Once `finalize` began it
only goes forward, because the recorded Proxy may be gone: `yoho-proxy` must carry this
operation's label (otherwise `needs_human`, nothing changed), a stopped replacement is started and
must answer, then the old container is removed if it is still there. Before `finalize` it goes
forward only when `verify` is recorded done, `yoho-proxy` is running and carries this operation's
label, and either `--resume` was asked or the recorded old Proxy is already gone. Otherwise it
first confirms the recorded Proxy still exists (an undo never removes the only Proxy; when it is
gone recovery stops with `needs_human` and deletes nothing), then undoes every begun step in reverse (remove the new and temp containers,
restore `current`, rename and start the recorded container), then checks that the recorded
container is `yoho-proxy`, running and answering, with no `-old` and no temp container. It writes
`rolled_back` (or `refused` when nothing changed) and removes the fence last. A failed undo writes
`needs_human` and keeps the fence. Running recovery again is a no-op. A fence that names another
operation is never touched. Volumes of both kinds are always kept.

Every route mutation of either kind checks the fence under its lock and exits 78
(`ErrProxySwitching`): the kamal shared wrapper, the Caddy CAS commit and `proxy route rm`. The
hint is "a Proxy switch is running on <server>; retry after it ends, or run
`yoho proxy switch --abort` if it crashed". `yoho doctor` reports a fence older than 10 minutes.
The source of truth is the Proxy's own state: kamal-proxy v0.10.4 persists the applied policy;
options it does not store, such as `drain_timeout`, use the documented default. Ownership comes
from the spec: `""` is the catch-all and `*` is literal (Astra P2, agy #7).

### Other packages

- **`deploy/cutover.go:620-685`:** `switchProxied` builds a RouteSpec and calls
  `proxy.DeployRoute(ctx, host, cfg, spec)`. `cfg` comes from `plan.Deploy.Proxy`, which exists.
  Add a `proxy config.ProxyConfig` field to `deploy.runner` (`cutover.go:61-81`) and fill it in
  **every** constructor: deploy, rollback, restart and Gate.
- **Swarm `swarm.go:830-864`:** the same `DeployRoute` and `RemoveRoute`. `removeStaleBridge`
  follows K5.
- **`deploy/diff.go:314-323`:** `NeedsBoot` dispatches by cfg and reports drift.
- **Package API, without breaking callers (agy #19):** these stay **unchanged** and remain
  kamal-only internals of the kamal driver:
  - `proxy.Deploy(ctx, host, service, target, opts)`;
  - `proxy.DeployArgs`;
  - `proxy.ServiceDeployOptions`;
  - `proxy.ParseRoutes`.
  The new API is:
  ```go
  type Kind string
  const (KindKamal Kind = "kamal-proxy"; KindCaddy Kind = "caddy")
  func KindOf(cfg config.ProxyConfig) Kind
  type RouteSpec struct {
      Name    string        `json:"name"`
      Targets []string      `json:"targets,omitempty"` // container:port, or tasks.x:port
      Options DeployOptions `json:"options"`           // add json tags to DeployOptions
  }
  func SpecFor(name string, p config.ServiceProxy) (RouteSpec, error) // wraps ServiceDeployOptions
  func DeployRoute(ctx, host, cfg config.ProxyConfig, spec RouteSpec) error  // dispatch by cfg
  func RemoveRoute(ctx, host, name string) error                        // dispatch by live kind
  // List(ctx, host) keeps its signature and dispatches by live kind in its own script (K4).
  type Capabilities struct {
      Kind Kind
      MetricsRequests, MetricsDuration, MetricsInFlight string
      MetricsByHost bool // true for caddy
      RouteConflictHint string
  }
  func CapabilitiesOf(k Kind) Capabilities
  var ErrHealthCheck, ErrProxyKindChanged, ErrProxyBusy, ErrProxySwitching, ErrOnDemandConflict error
  type ProxyKindDriftError struct{ Server string; Live, Want Kind }
  ```
  - Callers that pass a kamal target string today convert it with `strings.Split(target, ",")`.
  - The kamal `DeployRoute` joins `Targets` with `,` and calls the existing `Deploy`, so the argv
    is identical.
  - Route names are validated against `^[A-Za-z0-9][A-Za-z0-9_.-]*$` (Compose service names may contain uppercase).
- **`RouteConflictHint`** comes from the capabilities. Both kinds say `yoho proxy route rm <name>`
  (a new subcommand of `yoho proxy`, which dispatches by live kind). kamal's text may still mention
  the raw `docker exec` as an alternative.
- **`cli/proxy_upgrade.go:159-161`:** `status` prints the live kind, then the kamal list or the
  Caddy routes from `List`. There is no raw `kamal-proxy list` in the CLI.
- **`cli/doctor.go:1104-1176`:** report the kind, compare images only within one kind, and report
  drift.
- **`dash/traffic.go` (agy #14):**
  - `ProxyRoute` gains `Hosts` and `PathPrefixes`. `cli/dash.go:52` fills them.
  - For Caddy, request counts and 5xx come from `caddy_http_request_duration_seconds_count`, which
    has a `code` label. `caddy_http_requests_total` has no code. Latency comes from `_bucket`, and
    in-flight from `caddy_http_requests_in_flight`.
  - Count only `handler="reverse_proxy"`, so handlers are not counted more than once.
  - Group by the `host` label:
    - a host with one route goes to that route;
    - a host shared by path routes goes to the root route, and the route is marked "per-path
      split needs kamal-proxy";
    - wildcard routes match by suffix;
    - catch-all and on-demand routes get the remainder, marked "approximate".
  - The grep pattern for Caddy is `^caddy_http_` with no `-e` list.
- **`gate`:** the policy already refuses buffering and needs the exact custom-domains grant
  (`policy.go:660-675`), so keep that. Only the comments become neutral.
  - Scoped Apps cannot set Server-wide `proxy.*`. Verify that the Gate ignores or refuses the
    `proxy` block of a scoped App's Yoho file, and add a test that `proxy.kind` there is refused.
  - The Gate's own deploy path uses `DeployRoute` with the **live** kind, because the Gate does not
    own Server proxy config.
- **Capability refusals run in three places:** `config check` (merged Destination `ProxyConfig`
  plus the compose `x-yoho`), `composefile` check, and `Render`. The `Render` check means a
  rollback of an old kamal Release on a Caddy Server fails clearly instead of dropping options
  (agy #20).
- **Help text:** `cli/root.go:389` and `cli/swarm.go:129` say "the Proxy (kamal-proxy or Caddy)".

## Tests

Unit (no Docker; fake `remote.Host` or a fake `docker` on PATH, as in `routes_test.go:131`):
- **Kamal parity:** every existing test in `internal/proxy`, `internal/deploy`, `internal/swarm`,
  `internal/cli` and `internal/gate` passes. Asserted kamal argv does not change. The only edits
  allowed are where a test asserts a full script that now has the shared-lock wrapper (K3) or the
  `List` header (K4). List each such edit in the final report.
- **`caddy_render_test.go`** uses golden files `internal/proxy/testdata/caddy/*.json`, updated with
  `-update`. Cases:
  1. one TLS host;
  2. a Tunnel route (`:80` only, no redirect, `trusted_proxies`);
  3. a TLS root plus a path child that inherits TLS onto `:443`;
  4. A{`/`,`/api/admin`} interleaved with B{`/api`};
  5. multi-prefix strip (one rewrite per entry);
  6. CSV hosts and uppercase hosts;
  7. wildcard ordering (`*.a.b.c` before `*.b.c`);
  8. a catch-all plus an on-demand ask bridge (relative and absolute allow);
  9. staging and production policies, with the subjectless on-demand policy last;
  10. Swarm `tasks.` dynamic upstreams;
  11. `https_port: 0`;
  12. metrics on and off;
  13. `response_timeout` default 30s;
  14. buffering;
  15. `grace_period` never 0;
  16. the 404 fallback on every listener;
  17. deterministic bytes.
  - Error cases: a wildcard with TLS, an on-demand conflict, `max_response_body`, a case-insensitive
    duplicate.
- **`caddy_test.go`:**
  - CAS commit: success; conflict (exit 75) and retry; reload failure (exit 77, gen removed);
    identical config means no reload; kind changed (exit 76);
  - reconcile in its three cases;
  - `List`: absent container gives nil, stopped container gives an error;
  - the probe uses the health port and `/up`, sends decimal seconds, and passes on 2xx only;
  - drain: a count seen at 0, absent, a timeout warning, and the same targets giving no drain;
  - `BootWith`: settings change re-renders, the old container stays until the admin API is ready,
    and rollback.
- **`kind_test.go`:** `KindOf`, image default and match, drift error, kind header parsing, and
  that old-format output parses as kamal.
- **`switch_test.go` (cli):** refusal when `ProxyRoutes` is missing; dry-run output;
  `NormalizeRoute` equivalence; the rollback path.
- **Dash:** `parseTraffic` on a captured Caddy metrics sample (`testdata`), with codes, handler
  filtering, and host attribution.
- **Config, composefile and Gate refusals** with the Caddy kind. `upgrade_test.go` gets
  `CompareImages` for the Caddy tags, and the kind check before the downgrade check.

E2E (`YOHO_E2E=1`, new `internal/proxy/caddy_e2e_test.go`, local Docker, both kinds as subtests
where it makes sense):
- boot, deploy a route, curl `:80` with a Host header, and get 404 for an unknown host;
- cutover under load: three redeploys with 20 concurrent clients give zero non-2xx;
- a request that spans the reload (backend sleeps 3s) returns 200;
- `health_port` different from the traffic port;
- `docker restart yoho-proxy` keeps the routes;
- `proxy upgrade` keeps the `/data` volume and the routes;
- a Tunnel-style route: 200 on `:80`, not 308, and `X-Forwarded-Proto: https` reaches the backend;
- custom domains: through the ask bridge (`curl 127.0.0.1:9180/allow?domain=x` from inside the
  container), the docs' reference endpoint allows one host and denies another;
- `proxy switch` there and back, and rollback with a broken image;
- each golden file passes `caddy validate --config` in the image;
- if container DNS does not work locally, the test skips with a clear message.

CI: add a `proxy_kind: [kamal-proxy, caddy]` matrix to the `compose` and `swarm` jobs in
`.github/workflows/integration.yml`, pre-pull `caddy:2.11.9-alpine`, and template `__PROXY_KIND__`
into `test/integration/app`. Read `test/integration/run.sh` first.

Gates: `go build ./... && go vet ./... && go test ./...`. Then `YOHO_E2E=1 go test ./internal/proxy/
-run E2E -v` when local Docker is up.

## Docs

- `docs/adr/0024-caddy-second-proxy.md`: amends ADR 0004, including its "Upgrading" part. It
  carries the "Why Caddy" text from issue #117 and short versions of K1–K5, C1–C7 and S1–S2. Add
  a line to ADR 0004 that points to it.
- `GLOSSARY.md`: Proxy means "kamal-proxy (default) or Caddy".
- `docs/site/configuration.md`: `proxy.kind`, plus the capability and refusal table.
- `docs/site/zero-downtime.md`: the Caddy cutover and drain.
- `docs/site/custom-domains.md`: the bridge, and one on-demand route per Server.
- The Kamal migration page: kamal-proxy stays the default.
- New `docs/releases/next.md`, following `docs/releases/README.md`.
- `docs/decisions.md`: a line for "kind label absent means kamal" and for "flat entries in the
  Caddy renderer".
- JSON-schema descriptions in `internal/config/types.go`. Regenerate the schema with the
  repository's generator (find it; do not edit generated files by hand).

## Must not touch

- `go.mod` and `go.sum`: no new dependencies.
- Server resources outside `<root>/...`, the `yoho-*` containers and volumes, and the `yoho`
  network.
- No `docker compose down -v`. No commits (the orchestrator commits).
- kamal argv and the kamal config hash.

## Review log

Astra round 1 (on the draft):
1. Torn route and config state → **accepted**, C1–C3 generations and reconcile.
2. Custom-domain contract → **accepted**, C7 bridge.
3. Health port → **accepted**, C5.
4. "Absent upstream is not drained" → **rejected**. Tested 2026-12-08: a removed upstream stays
   listed with `num_requests: 1` until its request ends. The E2E keeps the spanning-request test.
5. Switch racing kamal mutations → **accepted**, K3 shared lock and kind check.
6. Lossy policy from `kamal list` → **accepted**, S1 and S2.
7. Ambiguous catch-all → **accepted**, S2 and `NormalizeRoute`.
8. Prefix ordering → **accepted**, C4 entries.
9. HTTPS verification → **accepted**, C6.

agy round 1 (on the draft):
- #1 lock cannot span Go rendering → **accepted**, C2 CAS commit in one script.
- #2 → covered by C1.
- #3 → C7, plus the policy order in C4.
- #4 effective TLS → **accepted**, C4.
- #5 `trusted_proxies` → **accepted**, C4.
- #6 "reload blocks on grace_period" → **rejected**: the reload returned in 0s with a 10s request
  in flight, which finished with 200. Two parts of #6 are **accepted**: `grace_period` is never 0,
  and identical config means no reload and no `--force`. The Swarm same-target drain is skipped
  (C5).
- #7 switch mechanics → **accepted**, S2.
- #8 an empty 200 on no match → **verified and accepted**, 404 fallback.
- #9 boot readiness and verification → **accepted**, C6.
- #10 settings snapshot → **accepted**, C1 and C6.
- #11 buffering → **accepted**, C4.
- #12 flat entries → **accepted**.
- #13 probe defaults → **accepted**, C5.
- #14 dash metrics → **accepted**.
- #15 drift race and swarm bridge → **accepted**, K5.
- #16 do not strip suffixes, plus kind-aware status and volume → **accepted**, C6.
- #17 access logs → **accepted**.
- #18 response timeout default → **accepted**.
- #19 keep signatures, no kamal label → **accepted**, K4 and the API above.
- #20 Gate already refuses, runner wiring, Render-level refusals → **accepted**.
- #21 CSV and case, wildcard with TLS, wildcard order → **accepted**, C4.
- #22 sentinel, command name, route-name validation → **accepted**.

Astra round 2 (on v2, same session), all **accepted**:
- Tunnel-only `:80` listener → C4: the container always listens on `:80`.
- Switch loses concurrent changes → S2 step 1: fence plus snapshot under the lock.
- The switch cannot use C2 before Caddy is live → S2 step 5: offline stage.
- Interrupted generation → C2 step 4: clean leftovers, fresh destination.
- Any 2xx approves → C7: `handle_response` maps non-200 to 403.
- Import cycle → S1: the `internal/proxy/spec` leaf package.
- Bind address in the HTTPS probe → C6.
