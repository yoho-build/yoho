# Zero-downtime & proxy

Every Service with `x-yoho.proxy` sits behind one shared kamal-proxy per Server (`yoho-proxy` container on the `yoho` network).

## Plan before you deploy

`yoho plan` shows, read-only, which Services would be updated without downtime (proxied), replaced with a brief stop (non-proxied or Stateful), created or deleted, plus Proxy routes and the Proxy container itself. `yoho apply` shows the same plan, asks for `yes` (or `--auto-approve`), and runs the flow below. `yoho deploy` is `apply --auto-approve`.

## Deploy flow

1. Hooks `pre-connect`, `pre-build`, `pre-deploy`.
2. Build and ship images, write secrets, compile the compose file per Server.
3. Start and readiness-gate release-command prerequisites, then run `release_command` in a one-off container from the new image. Failure aborts.
4. Start and readiness-gate Services by `depends_on` level: the non-Proxy Services of a level start with one `docker compose up` and converge stop-first, and Yoho waits for them concurrently; the next level starts only when the whole level is ready; proxied Services stage new containers next to old ones (`--scale <svc>=2 --no-recreate`). Thus a worker can depend on a new proxied API that depends on a database. An existing route switches only when every Service is ready; failure removes unswitched Proxy candidates. On a first deploy (no route yet, no old containers), a proxied Service's route goes live as soon as that Service is healthy, since nothing else serves it; if a later Service fails, those routes stay live and the failure names them.
5. kamal-proxy health-checks the new container (`health_path`, up to `deploy_timeout`), switches traffic, and drains the old one (`drain_timeout`).
6. Remove the old container, stale Proxy routes of Services that are no longer proxied, and local images of the App that no retained Release or container uses; hook `post-deploy`.

Stateful Services and other non-Proxy Services (including workers) are recreated stop-first, never automatically overlapped. Volumes are never removed.

Compose readiness requires every replica's enabled Docker healthcheck to be healthy, including an inherited image `HEALTHCHECK`. A non-Proxy Service with [`x-yoho.check`](configuration.md#service-checks) then must also pass that tcp, http or websocket check, run from the Server against each container, within the check's `timeout` (default 30s); a failure fails the deploy and names `yoho rollback <previous version>`. Exit, unhealthy state, or a restart observed while waiting fails the deploy before Proxy cutover. Without a healthcheck or `x-yoho.check`, Yoho explicitly reports the weaker guarantee: the process is running, not necessarily application-ready. Zero replicas skip readiness. A Service required by an active consumer's `depends_on` with `condition: service_completed_successfully` is a one-shot job: Yoho waits for exit status zero instead of requiring it to keep running; `restart: "no"` alone does not identify a job. A scaled-zero consumer does not impose a completion contract; an active consumer requiring completion from a scaled-zero job is rejected before startup. Absent `required: false` profile dependencies are omitted, while missing required dependencies fail preflight. Compose-run one-off containers are excluded from readiness and candidate counts and are never removed by this cutover cleanup.

Non-Proxy Services and release-command prerequisites have a 30-second minimum readiness deadline, extended to cover the effective healthcheck's `start_period` plus `(retries + 1) × (max(interval, start_interval) + timeout)` (Docker defaults apply when unset). A job without a healthcheck has the 30-second deadline; longer migrations should use `release_command`. Proxy Services retain their configured `deploy_timeout`. These gates apply on rollback too; old Release plans recover job classification from their saved Compose file, not today's configuration. A failed plain gate does not undo stop-first replacements already made; it prevents the subsequent Proxy switch, not all App downtime.

On Docker 25 or newer, Yoho compiles `start_period: 60s` and `start_interval: 1s` into a proxied or Stateful Service's healthcheck when neither is set, so the first probes run every second while the container starts. The first deploy after upgrading Yoho recreates each Stateful Service that has a healthcheck once, because the compiled healthcheck changed. A healthcheck that sets only timing and no `test` inherits the image's check and gets no fast-start fields; `yoho config check` warns when its `interval` is over 5s with no `start_interval` or `start_period`.

## Proxy HTTP probes

`x-yoho.proxy.health_port` probes a different port on each traffic target (1–65535), without changing `proxy.port` or publishing a host port. `health_timeout` is the timeout for **each HTTP probe**, expressed as a positive Go duration such as `750ms` or `2s`. Omit these fields to retain the traffic port and pinned kamal-proxy default probe timeout. Explicit port `0` and empty/zero/negative/invalid durations are rejected.

```yaml
x-yoho:
  proxy:
    port: 3000
    health_path: /ready
    health_port: 9090
    health_timeout: 750ms
    deploy_timeout: 47  # overall readiness/cutover deadline in seconds
```

The health endpoint must listen on the target's network-reachable interface, not only its loopback address. These settings do not change Docker `HEALTHCHECK`, container readiness, or restore gates. Both Compose candidates and Swarm VIP/task targets use them; Releases save them for rollback. Older Releases omit them and retain the original Proxy defaults and saved deploy/drain deadlines. Changing either field appears in `yoho plan` and is applied to the route.

## Path-prefix routing

Several Services can share one hostname by claiming disjoint `path_prefixes` (kamal-proxy `--path-prefix`):

```yaml
services:
  web:
    x-yoho:
      proxy:
        hosts: [app.example.com]
        port: 3000
  api:
    x-yoho:
      proxy:
        hosts: [app.example.com]
        path_prefixes: [/v1, /healthz, /mcp]
        strip_path_prefix: false
        port: 8080
```

Omitted or empty `path_prefixes` serves `/`. By default `strip_path_prefix` is `true` (matching kamal-proxy), so a request to `/v1/items` is forwarded as `/items`; set `strip_path_prefix: false` to forward the full path unchanged. When terminating TLS in the Proxy, set `tls: true` on the root-path (`/`) Service and omit `tls` on path-prefix Services for that host — kamal-proxy inherits TLS settings from the root Service on the same Server. Path prefixes and `strip_path_prefix` are diffed in `yoho plan`, checked for `(host, path)` collisions before deploy, and saved in each Release for `yoho rollback`.

## Failed deploys

Before removing fresh Proxy candidates, Yoho collects best-effort diagnostics: container State and exit code/OOM, plus the last two healthcheck results and up to 20 recent log lines **only for verified fresh candidates using this deploy's secret inventory**. Retained or unverified containers (including release prerequisites and plain Services) get state/exit/OOM metadata only: rotated values from their older generations cannot be safely redacted using today's inventory. An uncertain Proxy switch still diagnoses only its verified fresh candidates, never old replicas. Batch prerequisite startup failures sample up to 8 prerequisite Services fairly under one shared 30s/8-container/32 KiB budget; samples do not identify which Service caused the batch failure. Collection has a shared 30-second deadline independent of a cancelled deploy, at most 8 containers, and a 32 KiB output cap. Per-container State JSON is capped at 16 KiB; invalid/truncated JSON is omitted, never printed raw. Logs process at most 64 KiB of input per container and retain at most 2 KiB of redacted text. Known resolved/generated secrets (including escaped, multiline and short values) are masked before output limits; incomplete secret prefixes are discarded on interrupted collection. Full inspect, Config, environment and healthcheck commands are never collected. Unavailable diagnostics do not replace the original deploy error. On rollback, arbitrary health/log text is omitted when retained secret values are unavailable for redaction.

Failures report the phase and per-Service facts. With `--json`, `step_fail.failure_facts` adds `phase` and `services` entries (`service`, `convergence`, `proxy_route`). Compose convergence is `not-attempted`, `attempted`, or `complete`; prerequisite phases separately record startup/readiness attempts. **Complete means that Service passed convergence/readiness, not that the whole App was atomically committed.** Proxy route facts are `not-attempted`, `switched`, `retained` (a successful lookup observed no candidate targets), `absent`, or `uncertain`; non-Proxy Services use `not-applicable`. These are observations from this attempt, not a guarantee that a previous Release is healthy or still serves the whole App. A later route failure can leave earlier routes switched; a failed worker gate can leave its stop-first replacement in place. Uncertain Proxy candidates remain running for safety. Inspect `yoho app ps`, Proxy status and `yoho releases` before choosing recovery; no automatic data or migration undo occurs.

Swarm convergence diagnostics report bounded task state metadata from the manager (at most 8 Services, 4 KiB and 30 seconds). Arbitrary task Error, update Message, logs and stack-command output are omitted: normal deploy history, rollback, and automatic retained-spec recovery can all involve older secret inventories. Recovery warnings likewise omit arbitrary error text; original causes remain available internally through error unwrapping. Pre-command status-query failures list planned Services as `not-attempted/not-observed`: this read-only lookup failed before that phase issued an update/job command, not evidence of an attempted update or observed live convergence. This is phase-local, not an App-wide unchanged-state guarantee. Stack-command or post-command status-query failures include planned/existing Service facts as `attempted/unknown replicas=unknown`, rather than stale completion counts. Its failure facts report observed update states/replica counts; `proxy_route: not-attempted` means this phase has not reconfigured Proxy routes, **not** that a stable VIP still serves old tasks. Swarm can already have changed other Services, and rollback/paused states do not prove an App-wide rollback. Worker-node container health/log collection is not performed by this manager diagnostic path.

## Ports

Defaults are 80/443. If the Server already uses them: `proxy.http_port: 8080`, `proxy.https_port: 0`. Behind Cloudflare Tunnel, no published ports and no TLS are needed; see [Cloudflare Tunnel](cloudflare-tunnel.md). Customer-owned hostnames that are not listed on `proxy.hosts` use on-demand TLS; see [Customer-owned domains](custom-domains.md).

## Proxy logging

New or recreated Proxy containers inherit the Server's Docker default logging driver. Yoho adds `max-size=10m` only for `json-file` and `local`; it does not pass unsupported rotation options to `fluentd`, `syslog`, `journald`, or other drivers. `plan` and `proxy boot` use the same effective arguments. An already matching Proxy is left unchanged: changing the daemon default does not alter existing containers. App Services get the same kind of rotation by default: a Service without its own `logging` is compiled with `json-file` and `max-size: 10m`, `max-file: 3` unless the daemon default is another driver; set `logging` on the Service to choose anything else. See [Configuration](configuration.md#x-yoho).

## Proxy metrics

`proxy.metrics: true` starts `yoho-proxy` with kamal-proxy's `--metrics-port 9188`, published on the Server's `127.0.0.1:9188` only (never on a public address, whatever `proxy.bind` says). `yoho tui` and `yoho ui` read it over SSH to show traffic per proxied Service; see [Dashboards](dashboards.md#traffic). Changing `proxy.metrics` (or other Server-wide `proxy.*` settings) does not recreate an already running `yoho-proxy` during `yoho deploy` or `yoho apply` (it warns instead); run `yoho proxy boot` (or pass `--force`) to apply the change (brief proxy downtime; routes are kept). Other containers on the `yoho` network can also reach the endpoint at `yoho-proxy:9188`; it lists every route's request counts, not request contents.

```yaml
proxy:
  metrics: true
```

## Proxy client timeouts

Configure how long `yoho-proxy` waits on slow or idle client connections with `proxy.read_header_timeout`, `proxy.idle_timeout`, and `proxy.request_body_timeout` (passed to `kamal-proxy run` as `--read-header-timeout`, `--idle-timeout`, and `--request-body-timeout`). Defaults are `10s`, `60s`, and `60s` in kamal-proxy v0.10.2+; set any value to `"0"` to disable it. Behind an external load balancer such as AWS ALB (whose default idle timeout is 60s), raise `proxy.idle_timeout` above the load balancer's timeout (for example `120s`) to avoid keep-alive 502s. Apply changes with `yoho proxy boot` or by passing `--force` to `yoho deploy`/`yoho apply`.

## Upgrading the Proxy

Yoho pins one kamal-proxy version (`basecamp/kamal-proxy:v0.10.5`, the newest release when this was written). A newer Yoho may pin a newer one; `proxy.image` pins any tag yourself. The image is part of the Proxy's configuration fingerprint, so when the running `yoho-proxy` differs from the configured one:

- `yoho deploy`, `yoho apply`, and `yoho rollback` keep the running `yoho-proxy` as-is (neither upgrading nor downgrading it) and print a warning, so multiple Apps on different Yoho versions do not restart each other's traffic. Pass `--force` to recreate the Proxy during a deploy, apply, plan, or rollback.
- `yoho plan` warns about the drift without marking a change; `yoho plan --force` shows `proxy yoho-proxy: replace (brief downtime)` with `upgrade v0.10.4 -> v0.10.5` (or `downgrade`).
- `yoho proxy status` shows the running version and `upgrade available: vY` against the pinned one (no network call).
- `yoho proxy upgrade [-y]` does only the upgrade, on every Server of the Destination, one at a time. Use it in a maintenance window, outside a deploy.
- `yoho proxy boot [--force]` starts or reconfigures the Proxy (refusing to downgrade a newer running image unless `--force`).
- Versions older than `v0.10.5` trigger a security `error` in `yoho doctor` and a `SECURITY:` warning in `yoho proxy status`, `yoho plan`, and `yoho deploy` (without blocking urgent deploys; run `yoho proxy upgrade` to remediate).

`proxy upgrade` pulls the new image first: when the pull fails, nothing was stopped. It then recreates `yoho-proxy` with the same ports, flags, network and `yoho-proxy-config` volume. The volume holds the routes of **every** App on the Server, so other Apps keep their routes; they are not redeployed. Finally it lists the routes again and requires each to be identical (hosts, paths, TLS, targets, running) and to answer through the Proxy as it did before the upgrade. The probe is an HTTP request from the Server to the published HTTP port with the route's `Host` header, at the Service's `health_path` (`/up` for Apps other than the current one; a route that did not answer before is reported, not failed). Routes of a Tunnel-only Proxy (`http_port: 0`) are verified by the route list alone. On a failed check the new Proxy keeps running, the `post-proxy-reboot` Hook is not run, and the error names the route and the previous image. `pre-proxy-reboot` and `post-proxy-reboot` Hooks run around each Server (`YOHO_SUBCOMMAND=upgrade`); use them to drain the Server from a load balancer.

A move to an older version is refused unless `--allow-downgrade`: an older kamal-proxy may not read a newer state file. Yoho needs `kamal-proxy list --json` (v0.10.0 or later); upgrading from an older Proxy still works, but its routes cannot be compared before and after.

**Downtime.** kamal-proxy has no handover between two running versions, and two containers cannot publish the same host port, so the upgrade is a container stop and start: connections to every App on the Server are refused for a moment. Measured on the QA Server (Docker 29, `curl` every ~40 ms for two Apps while running `yoho proxy upgrade` from v0.10.0 to v0.10.2): requests failed for about 0.5 s (12 failed requests per App, none before or after). The command reports its own recreate time (about 1.2 s including the start-up wait). Treat this as "brief interruption, around a second", not zero downtime, and plan a maintenance window or drain the Server in the `pre-proxy-reboot` Hook. Established connections (WebSockets, long downloads) are dropped. Kamal documents the same trade-off for `kamal proxy reboot`.

## Caddy cutover

With `proxy.kind: caddy`, a deploy probes each new target from inside `yoho-proxy` (health port or traffic port, `/up` unless `health_path` is set, 2xx only) and then reloads Caddy. A removed upstream stays listed until its requests finish. Yoho waits up to `drain_timeout` (default 30s). A timeout is a warning: the new route is already serving. A reload that does not change targets, including a Swarm VIP, does not drain. Custom domains still allow a hostname only on HTTP 200; the ask bridge on `127.0.0.1:9180` turns every other status into 403, and a Server has one on-demand route.

## Commands

```sh
yoho proxy boot [--force]        # start or reconfigure the Proxy (--force allows downgrade)
yoho proxy status                # container, routes, version
yoho proxy upgrade               # recreate with the pinned Proxy image, verify routes
yoho proxy switch --kind caddy   # snapshot routes, swap the Proxy, replay the snapshot
yoho proxy switch --resume       # finalize a verified switch, otherwise roll it back
yoho proxy switch --abort        # roll the recorded container back
yoho proxy logs
```

`yoho secrets rotate` uses the same cutover for Services whose secret values changed and does not rebuild images.

## Rollback

`yoho releases` lists Releases (image digests and compiled compose). `yoho rollback VERSION` redeploys one with the same zero-downtime cutover. Volumes and migrations are not reverted. The last `retain_releases` (5) are kept.

Secrets are not rolled back: the Services keep the current secret values and generated values, so a rotated or leaked secret never comes back. A Release that reads a secret the current one lacks is refused with the missing names. `--with-release-secrets` runs the Release's own secrets generation instead and warns that rotated values come back. See [Secrets](secrets.md#rollback-keeps-the-current-secrets).

Each Release records the image IDs it ran. Image tags can move (the same Version built for another Destination on the same Server, or a rebuild), so rollback points a Yoho-built tag back at the recorded image before the cutover, and fails if that image is gone. Third-party tags such as `postgres:17` are not retagged; a moved one is a warning. Rollback also removes the routes of Services that the Release does not proxy.

Retention keeps the newest `retain_releases` successful Releases (with their secrets generations, including the one a rollback replaced), the current one, and the newest failed record, so failed deploys never push a rollback target out. If the route has switched but the old containers cannot be stopped, the deploy still succeeds and logs a warning with the `docker rm -f` to run. Changing only `x-yoho.release_command` or `x-yoho.check` is a plan change: the next deploy runs it even though no container is replaced. Yoho-built image tags include the Destination (`yoho/<app>-<destination>-<service>:<version>`).

## Locks

Each App Destination has one lock, a `lock/` directory in the App directory on its (first) Server (every Server for Roles) with `info.json` (who, command, Version, message, time) and an atomically published `lease` (ownership token, Server-clock expiry, operation ID, manual flag). `deploy` and `apply` take it before they build and ship, and hold it through the rollout and Tunnel, so a second deploy is refused at once, before it builds or retags this Version's image on the Server, naming the holder:

```
✗ [main] Acquire lock
  locked by alice@laptop (deploy 3f2a…) since 2026-11-03T12:00:11Z (expires in 9m45s); if the lock is stale (its run was killed), run `yoho lock release --force`
```

**Automatic lock TTL (`lock_ttl`):** By default, automatic operational locks expire after **10 minutes** on the Server clock (`lock_ttl: 10m`, configurable globally or per Destination in `yoho.yml`, range `30s`–`24h`, or `"0"` to disable). When a CI runner or laptop is killed before Server mutations begin (for example during a local build, plan, or secret resolution), the next command automatically clears the expired lock and logs a warning plus a `lock_expired_cleared` JSON event and audit entry. Local builds run with attempt-scoped tags and stop before expiry; once Server mutations begin, Yoho pins ownership through commit (or confirmed pre-irreversible recovery) and tracks mutating Server commands in `lock/writers/` so automatic takeover never overlaps an in-flight or interrupted Server write. An interrupted Server mutation blocks automatic takeover (and causes `--lock-wait` to fail fast) until you inspect Server state and run `yoho lock release --force`.

Exemptions (locks that keep `TTL = 0` and never auto-expire): manual locks (`yoho lock acquire`), Backups/restores and Scheduled Backups, `yoho app start`, `yoho db promote`, `yoho service move`, teardown (`remove`, `preview down`, `preview prune`), Swarm Destinations, WireGuard mesh Destinations, migration cutovers (`migrate`), `tunnel route`, deploys using `registry`, `transport.mode: pussh`, `builder.location: remote`, or `builder.location: server`, commands with active locked Hook scripts, and Gate locks (which use `PID + BootID` stale-lock detection). Upgrade all CLIs and CI runners that deploy to a Destination before relying on automatic expiry or `--force` takeover protection; older binaries do not check lock tokens on unlock.

`rollback`, `secrets rotate`, `backup run`, `backup restore`, `backup drill`, `schedule install` and Scheduled Backups take the same lock. With `--lock-wait` (15 minutes, deliberately longer than the 10-minute default `lock_ttl`) or `--lock-wait=DURATION`, `deploy`, `apply`, `rollback`, `secrets rotate` and `backup run|restore|drill` wait instead, checking every 15 seconds and printing who holds it and when it expires (`--json`: `step_wait` events with a `holder` object, `lock_expired_cleared` if an expired lock was taken over, then `lock_acquired`). The default is to refuse.

```sh
yoho lock acquire -m "database maintenance"   # hold it by hand (never expires)
yoho lock status                               # who holds it, since when, expiry, why
yoho lock release                              # release a lock taken with acquire
yoho lock release --force                      # also a lock a killed command left (refuses live Server writers)
```

While a lock taken with `yoho lock acquire` is held, deploys and rollbacks refuse with its message, and a Scheduled Backup is skipped (``skipped: the Destination is locked by hand (…); this Scheduled Backup runs again at its next time after `yoho lock release` ``). `yoho lock release` without `--force` refuses a lock a command holds: wait for it, or use `--force` when that run was killed. Even with `--force`, Yoho refuses to remove a lock whose Server command is provably still running. `--json` emits a `lock` event (`action`, `locked`, `performer`, `command`, `version`, `message`, `since`, `manual`, plus `expires_at`, `expired`, `ttl_seconds`, `active_writer`, `interrupted_writer`, `committing` when applicable). A held Destination gate (`<root>/appdirs/<app>/d/<destination>/gate`, taken for a moment by every lock taker) is not the lock: remove it by hand when a killed run left it.

## Failure behavior

These Compose scenarios are exercised by the integration workflow's `faults`
job, one disposable runner per fault. A failed command never implies an automatic
rollback. Inspect the outcome and Server state before recovering a stale lock.

| Fault | Expected outcome and recovery |
| --- | --- |
| SSH lost during deploy | Exit 14 / `unknown` once mutation started; never infer success from disconnect. Old route remains available in the tested interruption while the new web candidate is awaiting readiness. After the failed process exits, release any leftover lock with `yoho lock release --force`, then repeat apply. A later interruption may already have switched traffic. |
| Concurrent apply | Second command exits 11 / `failed` while the first holds the Destination lock; no interleaved Release. Alternatively pass `--lock-wait`. Repeat apply after the first finishes. |
| Yoho root full | Exhaustion in the pre-deploy Hook (after operation and Release preparation) aborts before rollout with nonzero / `failed`; the previous Release keeps serving and its record stays valid JSON. Free space and repeat apply. The test exhausts a limited tmpfs holding the Yoho root, not Docker's data root; it does not promise rollback for disk exhaustion after cutover. |
| Docker daemon interrupted during deploy | The test waits for the running web candidate with the new Version and excludes release-command one-offs. With no changed Service in the operation record, exit 1 / `failed` is correct; with changed Services, require 13 / `partial` or 14 / `unknown`. Unknown/14 also covers lost observations before any recorded change; never false success. Restart Docker, inspect state, then repeat apply to converge. Availability during the daemon outage is not guaranteed. |
| Server reboot (Docker restart simulation) | With `restart: unless-stopped` on Services, the Proxy and running Services return without a Yoho mutation. HTTP health, all three Service health checks, a worker job and the recorded operation's status are checked before another apply. Full kernel/OS reboot is not simulated. |
| Backup interrupted by SIGINT | Exit 14 / `unknown`; no newly published successful Backup in the tested quiescence interruption. The backed-up Service and other owned volume writers paused by Backup are unpaused through cleanup. This fixture’s Web and worker Services are not paused. Repeat Backup after verifying state; an interruption after publication can leave a complete valid Backup. |

Run locally only on a disposable Linux machine:

```sh
mkdir -p qa/resilience
go build -o "$PWD/qa/resilience/yoho" ./cmd/yoho
YOHO_E2E=1 YOHO_E2E_DISPOSABLE=1 YOHO_E2E_FAULTS=ssh,lock,disk,docker,reboot,backup \
  bash test/integration/faults.sh
```

SSH key authentication to `$USER@127.0.0.1`, Docker and passwordless sudo are
required. Select any comma-separated subset with `YOHO_E2E_FAULTS`. The tests
change the runner's firewall and Docker service and use port 18080. They must
never run on a Server hosting unrelated Apps.
