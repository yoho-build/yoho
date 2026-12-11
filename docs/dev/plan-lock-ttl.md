# Plan: Destination lock TTL (`lock_ttl`, Option A)

Status: implemented (verified by `azure-sol-review` across plan and implementation reviews, 0 remaining P1s, all P2s resolved; `go build ./... && go vet ./... && go test ./...` passing).

## Problem

Every mutating Yoho command takes `<app dir>/lock` (an atomic `mkdir` directory with `info.json`) on the Destination's Server(s) (`internal/deploy/lock.go`). Today, non-Gate locks have **no TTL, no ownership token, and no Server-mutation completion tracking**:

- Only Gate locks (`internal/gate/lock.go`, `ClearStaleLock`) check process liveness (`PID` + `/proc/sys/kernel/random/boot_id`), because the Gate runs on the Server.
- Operator and CI runs (`gitlab-runner`, GitHub Actions, laptops) hold the lock over SSH. When a CI job is canceled (`SIGKILL`), OOMs, or loses SSH during `buildAndShip` or between steps, `unlock` never runs and `<app dir>/lock` stays on the Server forever.
- The next deploy with `--lock-wait` (default 15m) polls every 15s until it times out and fails with exit 11, forcing manual intervention (`yoho lock release --force`).
- `unlock` currently runs unconditional `rm -rf <lock dir>` without verifying ownership or active Server writers, and `LockInfo.Time` records the client's wall clock rather than the Server's.

## Goal

Bound Destination operational locks to **10 minutes by default**, configurable in the Yoho file (`lock_ttl`, globally and per Destination), with crash-safe atomic publication/retirement, strict completion-tracked Server writers, attempt-isolated local build tags, mutation-phase pinning, ownership fencing across all forward and recovery writes, and token-checked release:

```yaml
app: screenkite
lock_ttl: 10m # default when omitted; "0" or "0s" disables automatic expiry

destinations:
  production:
    servers: [hostinger]
    lock_ttl: 20m # optional per-Destination override
```

### Non-goals & Safety Exemptions

All paths whose writes cannot be fenced or tracked to completion under the Destination lock keep **`TTL = 0`** (non-expiring, matching today's behavior):

- **No background heartbeat / lease-renewal goroutines (Option A).** Simple static Server-clock TTL only; no periodic SSH renewal loop.
- **Manual maintenance locks (`yoho lock acquire -m MESSAGE`) never auto-expire (`TTL = 0`).**
- **Backup, Scheduled Backup, and Stateful `service move` locks (`TTL = 0`).** Multi-GB dumps/restores (and `yoho service move`, ADR 0019) legitimately exceed 10m; Scheduled Backups already run on the Server under systemd and their own `timeout_sec` (default 6h).
- **App/Preview teardown (`remove`, `preview down`, `preview prune`, `TTL = 0`).** Teardown deletes `<app dir>` (which holds `lock/` and `lock/writers/`), so keeping teardown on non-expiring locks avoids moving the lock outside the App directory layout.
- **Swarm Destinations (`runtime: swarm`, `TTL = 0`).** Swarm runs detached release commands (`internal/swarm/swarm.go`) and ships to worker nodes while locking only the manager.
- **Migration cutover (`deploy --cutover`, `rollback --cutover`, `destinations.<name>.migrate != nil`, `TTL = 0`).** Cutover must retain ownership through stop, journal, Cloudflare ingress switch, and `on_failure: restart_old` recovery (ADR 0012).
- **Cloudflare Tunnel ingress API commands (`tunnel route`, `TTL = 0`).** `PutConfig` submits a full ingress configuration without provider-side CAS. (`reconcileTunnel` during `deploy`/`apply` only manages the local `cloudflared` Docker container via `GuardedHost` and does not call `PutConfig`.)
- **Registry, `pussh`, and remote Builder shipping (`cfg.Registry != nil`, `cfg.Transport.Mode == "pussh"`, or `cfg.Builder.Location == "remote"`, `TTL = 0` for build/ship commands).** Local `docker push` to mutable shared Version tags, out-of-band `docker pussh`, and shared remote Builder tags cannot be fenced on the Destination Server; when `TTL > 0` and `transport.mode` is `auto` (with no `registry`), `transport.Push` sets `ForceLoad: true` (skipping both `pussh` and Apple `container` layer-pull) so shipping runs inline through guarded `docker load`. Setting `lock_ttl: "0"` keeps `pussh` / layer-pull enabled in `auto` mode.
- **Commands with active locked Hooks (`TTL = 0`).** When Hooks are enabled and any Hook script that runs under `YOHO_LOCK=true` (`pre-build`, `pre-deploy`, `post-deploy`, `pre-app-boot`, `post-app-boot`, `pre-proxy-reboot`, `post-proxy-reboot`, `pre-cutover`, `post-cutover`) exists in the Hook directory (`hooks.HasAny`), the command is exempt (`TTL = 0`) because arbitrary local Hook executables can initiate unguarded SSH writes to `YOHO_HOSTS`. Apps without locked Hooks (the common case) get full `lock_ttl`.
- **Gate locks keep their existing `PID + BootID` liveness check (`gate.ClearStaleLock`, `TTL = 0`).**
- **`app_dir` migration (`internal/deploy/appdir.go`) does not auto-clear expired locks.**
- **`yoho lock release` without `--force` keeps its manual-only rule.**
- **Coordination gate (`<root>/appdirs/<app>/d/<dest>/gate`) is never broken on retry exhaustion.** A genuinely stranded gate keeps its explicit path hint for manual removal.

Note on Server lock coverage: because Swarm is exempt and `config.Validate` already forbids multiple Compose Servers without Roles, **every TTL-enabled Destination locks every Server it writes to** (1 Server for single-Server Compose, all Servers for Roles).

## Configuration (`internal/config/`)

Add an optional duration field at top level and per Destination (flat naming matching `retain_releases` and `destinations.<name>.app_dir`):

- `Config.LockTTL string` (`json:"lock_ttl,omitempty"`)
- `Destination.LockTTL string` (`json:"lock_ttl,omitempty"`)

Defaults and constants in `internal/config/lock.go`:

- `DefaultLockTTL = 10 * time.Minute`
- `MinLockTTL = 30 * time.Second`
- `MaxLockTTL = 24 * time.Hour`

Parsing and validation (`config.Validate`):

- Empty string `""` means unset (inherit top-level, or `DefaultLockTTL` if both unset).
- Non-empty string must parse via `time.ParseDuration`:
  - `d == 0` (e.g. `"0"`, `"0s"`): explicitly disables automatic lock expiry (returns `0`). Because `"0"` is non-empty, `destinations.<name>.lock_ttl: "0"` cleanly overrides a non-zero top-level `lock_ttl`.
  - `d < 0`: validation error.
  - `0 < d < MinLockTTL` or `d > MaxLockTTL`: validation error naming the allowed range (`30s` to `24h`, or `0` to disable).
  - Fractional seconds (`d%time.Second != 0`) are rejected so Server-side integer epoch math (`ttl_seconds`) is exact.
- Resolution helper:
  - `(c *Config) ResolveLockTTL(dest Destination) time.Duration` checks `dest.LockTTL`, then `c.LockTTL`, else `DefaultLockTTL`.
  - `(c *Config) LockTTLDuration(destName string) time.Duration` delegates to `c.ResolveLockTTL(c.Destinations[destName])`.
  - **Preview template inheritance (ADR 0015):** `config.PreviewDestination(d)` preserves `d.LockTTL`, and CLI resolves TTL via `a.cfg.ResolveLockTTL(a.dest)`. Generated preview Destinations (`preview-pr-42`) inherit `previews.from`'s `lock_ttl` override.
- JSON Schema (`internal/config/schema.go`) reflects the `json` and `jsonschema` struct tags.

## TTL Scope Matrix

| Command / Caller | TTL applied | Notes |
| --- | --- | --- |
| `deploy`, `apply`, `preview up` (Compose & Roles, no `migrate`, no `registry`, `transport.mode != pussh`, `builder.location != remote`, no locked Hooks) | `cfg.ResolveLockTTL(dest)` (default `10m`) | Local build uses attempt-scoped tag & bounded by `lock.Context`; `ForceLoad: true` routes both Docker & Apple `container` via guarded `load`; pin acquired across all hosts before first Server mutation |
| `rollback` (Compose & Roles, no `--cutover`, no locked Hooks) | `cfg.ResolveLockTTL(dest)` | Runs via `GuardedHost`; pin acquired before rollout/`finish` |
| `secrets rotate` (Compose & Roles, no locked Hooks) | `cfg.ResolveLockTTL(dest)` | Runs via `GuardedHost`; pin acquired before rollout/`finish` |
| `app stop`, `app start` (Compose & Roles) | `cfg.ResolveLockTTL(dest)` | Runs via `GuardedHost` |
| `db promote` (Compose & Roles) | `cfg.ResolveLockTTL(dest)` | Runs via `GuardedHost` |
| `schedule install`, `schedule remove` (Compose & Roles) | `cfg.ResolveLockTTL(dest)` | Runs via `GuardedHost` (single-shell sudo wrapper) |
| `service move --cleanup-source` | `cfg.ResolveLockTTL(dest)` | Short container/route cleanup; runs via `GuardedHost` |
| `yoho lock acquire -m ...` | `0` (never expires) | Hard-enforced in `AcquireLock` whenever `info.Command == ManualLockCommand` |
| `backup run`, `backup restore`, `backup drill`, `backup list`, `schedule run` | `0` (exempt) | Multi-GB backups legitimately exceed 10m; Scheduled Jobs use systemd `timeout_sec` |
| `service move` | `0` (exempt) | Takes a full Backup + restore under the Destination locks (ADR 0019) |
| `remove`, `preview down`, `preview prune` | `0` (exempt) | Deletes `<app dir>` containing `lock/` |
| Any command on `runtime: swarm` | `0` (exempt) | Detached release commands and unguarded worker shipping |
| `deploy --cutover`, `rollback --cutover` (`dest.Migrate != nil`) | `0` (exempt) | Must retain ownership through stop, journal, Cloudflare switch, and `restart_old` recovery |
| `tunnel route` | `0` (exempt) | External Cloudflare `PutConfig` without provider CAS |
| `deploy`, `apply`, `preview up` with `cfg.Registry != nil`, `transport.mode: pussh`, or `builder.location: remote` | `0` (exempt) | External/shared mutable tags or out-of-band plugin cannot be Server-fenced |
| Commands with active locked Hook scripts | `0` (exempt) | Local Hooks run with `YOHO_HOSTS` and `YOHO_LOCK=true` outside `GuardedHost` |
| Gate (`internal/gate/operation.go`) | `0` (exempt) | Uses Server-local `PID + BootID` via `gate.ClearStaleLock` |

## On-Server Lock Protocol and Safety Invariants

### Directory layout inside `<canonical>/lock/`

```text
<canonical>/lock/
  info.json     # LockInfo JSON (human/audit/status metadata; adds optional operation_id, ttl_seconds)
  lease         # single 4-line atomic file (mode 0600): "<token>\n<expires_at_unix>\n<operation_id>\n<manual:0|1>\n"
  writers/      # mode 0700; durable record of in-flight or uncertain/interrupted Server mutations
  committing    # optional marker file (mode 0600) pinned across all locked hosts before Server mutation until committed or confirmed recovery
```

Each file in `writers/` represents one mutating Server command invocation (`<pid>`), containing `<pid>\n<pgid>\n<boot_id>\n<proc_start>\n` (mode 0600).

**Single-inode atomic `lease` record:**
- `lease` stores all 4 ownership fields (`token`, `expires_at_unix`, `operation_id`, `manual`) in ONE file written inside the staging directory and published atomically via `mv`.
- Reading `lease` in `Verify`, `ReadLock`, and `operation.Read` therefore ALWAYS reads `token`, `expires_at_unix`, `operation_id`, and `manual` from the **exact same lock generation** — it is impossible to pair generation N's `operation_id` with generation N+1's unexpired `expires_at_unix`.

**Strict completion-tracking invariant:**
- Every command executed through `GuardedHost` is **assumed mutating by default** (`remote.Cmd.ReadOnly == false`).
- Before executing a mutating command, the wrapper writes `lock/writers/$$` under `GateDir`.
- The wrapper removes `lock/writers/$$` **ONLY** when **BOTH `yoho_sig == 0` AND `yoho_rc == 0`** (foreground command completed cleanly with exit status 0 and no signal received by the wrapper).
- If the wrapper is killed (`SIGKILL`, `HUP`, `INT`, `TERM`) OR the foreground child is killed on its own (`rc >= 128`) OR returns any non-zero exit (`rc != 0`, including a Docker client connection error after the daemon accepted the request): **`lock/writers/$$` is RETAINED on disk** as a durable uncertain-mutation record.
- Only genuinely read-only probes that may legitimately exit non-zero (`test -d` pre-checks in `compose.go`, `waitHealthyScript` polling in `cutover.go`, `docker inspect`/`docker ps`/`ls`/`readlink` inspections) set `remote.Cmd.ReadOnly = true`. Read-only commands do not register in `writers/`.
- **Automatic expired-lock takeover AND normal `Unlock` BOTH require `writers/` to be completely empty AND `committing` absent.**

**Mutation-boundary commit pin (`<lock>/committing`) with atomic all-host admission rollback:**
- **When pinned:** `lock.PinCommit(ctx)` is acquired across **every locked Server** right before the **first Server-side tag/runtime/metadata mutation**:
  - In `apply`/`deploy`: right before `HoldVersionImages` + shipping (or `builder.location == "server"` build); if `--skip-build` / no images to ship, right before `rollout` (including `release_command`, `r.cutover`, orphan/stale route removal, and `finish`).
  - In `rollback` and `secrets rotate`: right before `rollout` (covering `release_command`, `r.cutover`, and `finish`, even when all Services are stopped and no routes or orphans change!).
  - `Compose.finish` also calls `d.PinCommit(ctx)` if not already pinned (defense in depth for any direct caller).
- **All-host admission & rollback protocol (`Lock.PinCommit`):**
  - Pinning iterates over every locked Server in sorted order, taking `GateDir`, verifying `token == our_token` AND `(expires_at == 0 || now < expires_at)` (failing with `*LockLostError` if expired or replaced!), and writing `<lock>/committing`. (Idempotent if already pinned.)
  - **If pinning fails on Server `k` (expiry, replacement, or SSH error where Server `k` may have written the pin before the reply was lost):** `PinCommit` immediately runs `UnpinCommit` (using `context.WithoutCancel(ctx)`, checking `token == our_token`) on **Servers `0..k` (including `k` itself!)** before returning the error. If unwinding fails on any host (e.g. persistent disconnect after writing the pin), `PinCommit` joins and reports the exact host name(s) whose pin cleanup is unconfirmed, instructing the operator to run `yoho lock release --force` once reachable.
- **While pinned (`<lock>/committing` present):**
  - `AcquireLock` refuses automatic expiry takeover (`held_committing`).
  - `GuardedHost` requires `token == our_token` (allowing shipping, rollout, `release_command`, route switches, `finish`, and confirmed `RestoreVersionImages` to finish without mid-sequence expiry stranding an uncommitted Version tag or live traffic ahead of `current`).
- **When unpinned (`Lock.UnpinCommit`):**
  - Unpinned **ONLY** when:
    1. The operation **committed** (`committed == true` after `c.finish` updated `release.json` and `current` across all Servers), **OR**
    2. The operation failed **before any irreversible runtime change** (no `release_command` ran, no Proxy route switched, no live Service replaced, no orphan/stale route deleted) **AND** `RestoreVersionImages` confirmed `true` on every host (and all candidate cleanup succeeded).
  - If an irreversible step ran and failed (`committed == false`), OR if `RestoreVersionImages` failed/was unconfirmed, OR if the process crashed mid-mutation: **`<lock>/committing` is intentionally RETAINED on disk**, blocking automatic takeover and `Unlock` until operator inspection + `yoho lock release --force`.

**Attempt-isolated local build & transport (shared CI Docker daemon safety):**
- When `builder.location` is `local` (default) and `lock.Token != ""` (`TTL > 0`):
  - `build.Images` builds each Service to a **bounded attempt-scoped local tag** (`<repo>:yoho-try-<sha256(tag)[:12]>-<token[:8]>`, always ≤ 34 chars so 128-char Versions never exceed Docker's 128-char tag limit) instead of the shared `<ref>`, cleaning up the local attempt tag in a defer after `buildAndShip` returns.
  - Two CI jobs sharing `/var/run/docker.sock` therefore never overwrite each other's local image tags.
  - `transport.Push` receives `LocalRefs` (mapping final `Ref` → local attempt tag) and `ForceLoad: true`:
    - **Local inspection (`localIDs` / Apple `container` fingerprint):** inspects the **attempt tag** (`LocalRefs[ref]`), never the shared final `Ref`, storing the local image ID keyed by final `Ref`.
    - **Server comparison (`missing`):** compares that local image ID against the **final `Ref`** on the Server (never falsely skipping or failing on a fresh runner).
    - **Export & guarded load (both Docker and Apple `container`):** `ForceLoad: true` bypasses both `pussh` and Apple `container` layer-pull, streaming the **attempt tag** archive into `GuardedHost.Run` on each Server, which loads the archive, retags `attemptRef` → `finalRef`, and removes the temporary `attemptRef` tag on the Server (all under the already-acquired mutation pin!).

Why this protocol (pure POSIX `sh`, zero external tools required):
- **Atomic single-record generation:** `token`, `expires_at_unix`, `operation_id`, and `manual` live in one `lease` file published atomically via `mv`.
- **No external dependencies (`flock` / `timeout` not required):** works identically on Debian, Ubuntu, Alpine/BusyBox, RHEL, and macOS local tests.
- **Server clock only:** `yoho_now=$(date +%s)` and `yoho_new_exp=$((yoho_now + TTL))` are computed solely on the Server.
- **Metadata compatibility vs mixed-version writers:**
  - Legacy lock (no `lease` file): `yoho_exp` is `0` → never auto-expired (still requires `--force`).
  - Older binary reading a new lock: reads `info.json` and ignores `lease`, `writers/`, `committing`.
  - **Upgrade requirement (documented in Upgrade Notes):** older Yoho binaries run unconditional `rm -rf lock` on unlock and do not register in `writers/` or check `lease`. Upgrade every CLI / CI runner writing to a Destination before relying on automatic expiry or `--force` takeover protection.

### 1. Crash-safe atomic publication, retirement, and takeover (`AcquireLock`)

`AcquireLock` runs under the per-Destination coordination gate (`safepath.LockTaker`, `<root>/appdirs/<app>/d/<dest>/gate`):

1. Go generates a fresh 16-byte crypto-random hex `token` (32 hex chars).
2. If `info.Command == ManualLockCommand`, Go forces `info.TTLSeconds = 0` unconditionally.
3. On the Server (with `safepath.Script` + `safepath.LockTaker` active; gate held until script EXIT):
   - Sweep leftover staging/retirement dirs from earlier killed runs:
     `for yoho_d in "${q}.tmp-"* "${q}.old-"*; do [ -d "$yoho_d" ] && [ ! -L "$yoho_d" ] && rm -rf "$yoho_d"; done`
   - Read `yoho_now=$(date +%s)` and compute `yoho_new_exp=0`; if `ttlSeconds > 0`, `yoho_new_exp=$((yoho_now + ttlSeconds))`.
   - Helper `yoho_lock_stage`: creates `yoho_tmp=$(mktemp -d "${q}.tmp-XXXXXX")` (mode 0700), `mkdir -m 0700 "$yoho_tmp/writers"`, writes stdin → `"$yoho_tmp/info.json"` and writes `"$token\n$yoho_new_exp\n$op_id\n$manual_flag\n"` → `"$yoho_tmp/lease"` (using `printf '%s\n'`). On any write failure, cleans up `"$yoho_tmp"` and exits 1.
   - Helper `yoho_writers_state "$q"` (inspects `<lock>/writers/*`):
     - No regular non-symlink entries → `empty`.
     - Any entry live (Linux: `w_boot == cur_boot` AND (`kill -0 "$pid"` with matching `/proc/$pid/stat` field 22, OR `pgid > 0 && kill -0 "-$pgid"`); non-Linux: `kill -0 "$pid"` or `kill -0 "-$pgid"`) → `active`.
     - Non-empty, none live → `interrupted`.
   - Helper `yoho_lock_retire "$q"` (atomic retirement): `yoho_old="${q}.old-$$"; mv "$q" "$yoho_old"; rm -rf "$yoho_old"`.
   - Check `"$q"`:
     - **Missing** (`[ ! -e "$q" ] && [ ! -L "$q" ]`): `yoho_lock_stage`, `mv "$yoho_tmp" "$q"`, print `acquired\t$yoho_now\t$yoho_new_exp\n`.
     - **Exists** (`[ -d "$q" ] && [ ! -L "$q" ]`):
       - Read `"$q/lease"` (if `[ -f "$q/lease" ] && [ ! -L "$q/lease" ]`) → `yoho_old_tok`, `yoho_exp` (numeric else `0`).
       - **If `yoho_exp > 0 && yoho_now >= yoho_exp`**:
         - If `[ -e "$q/committing" ]`: print `held_committing\t$yoho_now\t$yoho_exp\n` + `info.json` (`LockedError{Committing: true}`).
         - Else check `yoho_writers_state "$q"`:
           - **`active`**: print `held_active\t$yoho_now\t$yoho_exp\n` + `info.json` (`LockedError{ActiveWriter: true}`).
           - **`interrupted`**: print `held_interrupted\t$yoho_now\t$yoho_exp\n` + `info.json` (`LockedError{InterruptedWriter: true}`).
           - **`empty`**: capture `yoho_old_info`, run `yoho_lock_stage` **first**, call `yoho_lock_retire "$q"`, `mv "$yoho_tmp" "$q"`, print `acquired_expired\t$yoho_now\t$yoho_new_exp\t$yoho_exp\n` + `$yoho_old_info`.
       - **Else**: print `held\t$yoho_now\t$yoho_exp\n` + `info.json`.
4. Go parser accepts bare `"acquired"` / `"held"` (for lightweight test doubles) and all tab-delimited statuses.

### 2. Token-, writer-, & commit-checked release (`Lock.Unlock`) and safe `ReleaseLock`

- **`Lock.Unlock(ctx)`** (under `GateDir`, without migration-journal refusal):
  - Missing `"$q"` → `missing` → `nil`.
  - Token mismatch → leave `"$q"` untouched, print `stolen\t...` + `info.json` → `*LockLostError{Reason: "replaced"}`.
  - Token matches, but `[ -e "$q/committing" ]` or `yoho_writers_state "$q"` != `empty` → **do not retire `"$q"`**, return `*LockedError` (`ActiveWriter` / `InterruptedWriter` / `Committing`), keeping `lock/` as a durable blocking record.
  - Token matches and `writers/` empty and `committing` absent → `yoho_lock_retire "$q"` → `nil`.
  - `AcquirePreviewLock` uses token-checked atomic retirement on `preview.lock` (without `GateDir`).
- **`ReleaseLock(ctx, host, app, dest, force)`**:
  - Always takes `GateDir` via `safepath.Gate()` (`yoho_gate_take`) — **never breaks a held `GateDir` on retry exhaustion**.
  - Refuses `!force && command != ManualLockCommand`.
  - Even with `force == true`: checks `yoho_writers_state "$q"`; if **`active`** (live Server writer PID/PGID running right now), refuses with `*LockedError{ActiveWriter: true}`. If `empty` or `interrupted` (including leftover `committing` after operator inspection), calls `yoho_lock_retire "$q"`.

### 3. Ownership Fencing (`GuardedHost` + Pre-mutation Pin)

1. **`deploy.GuardedHost(host, app, dest, token)`** (implements `remote.Host` + `Unwrap() remote.Host`):
   - `remote.UnwrapHost(h remote.Host) remote.Host` lets `*remote.SSH` inspections in `internal/build/build.go`, `internal/build/direct.go`, and `internal/transport/transport.go` read SSH target/args while keeping all `Run`/`Output`/`WriteFile` calls going through `GuardedHost`.
   - When `cmd.ReadOnly == true`: runs directly on inner host without registering a writer marker (read-only probes never mutate the Server).
   - When `cmd.ReadOnly == false` (default) for `Run`, `Output`, and `WriteFile` (via `writeFileScript` on `GuardedHost.Run`):
     - Single-shell inline wrapper (handles both `Sudo: false` and `Sudo: true` in ONE shell, zero separate SSH session):
       1. Runs as the deploy user (`Sudo: false` on the outer shell). Takes `GateDir`, verifies `lock/lease` matches `token` AND (`[ -e "$q/committing" ]` OR `expires_at == 0` OR `now < expires_at`).
       2. If NOT owned or expired: drops `GateDir`, prints `yoho-lock-lost\t<reason>\t<now>\t<exp>\n<info.json>` to stderr, exits with dedicated exit code **86** (zero lines of payload execute). `GuardedHost` translates exit 86 into `*deploy.LockLostError`.
       3. If valid: writes `<lock>/writers/$$` (`<pid>\n<pgid>\n<boot_id>\n<proc_start>\n`), **immediately drops `GateDir`**.
       4. Sets `yoho_sig=0; trap 'yoho_sig=1' HUP INT TERM` and runs payload in foreground isolated subshell `( <payload> )` (or `sudo -n sh -c <quoted payload>` when `cmd.Sudo == true` and host uses sudo).
       5. **ONLY IF `yoho_sig == 0 && yoho_rc == 0`**: `rm -f "$yoho_wf"`. Otherwise keeps `"$yoho_wf"` on disk!
   - **Unguarded channels (intentional):**
     - `Lock.Unlock`, `Lock.Verify`, `Lock.PinCommit`, `Lock.UnpinCommit` keep the raw `remote.Host`.
     - `auditRun` (`<root>/audit/...`) and `operation.Save` (`operations/<own-ID>.json`) keep the raw `remote.Host` so failed operations can record their `finished` outcome after lock loss.
     - `ReadFile` passes through (read-only).

2. **Local-build deadline + mutation-boundary pin (`apply.go`, `deploy.go`)**:
   - **Local builds** (before touching the Server) run under `lock.Context(ctx)` (deadline = `acquireStart + ttl - safetyMargin`) with attempt-scoped tags (`<ref>-yoho-<token[:8]>`), canceling slow builds cleanly before `expires_at` with zero Server mutations and zero shared-daemon tag interference.
   - **Server mutations do NOT use a premature local `ctx` deadline** (never abandon an in-flight `docker load` or `docker compose up` daemon call).
   - Right before the first Server mutation (`HoldVersionImages` + shipping / `builder.location == "server"`, or before `rollout` when `--skip-build` / `rollback` / `secrets rotate`), acquire the all-host commit pin via `lock.PinCommit(ctx)` (checking `token` + unexpired, rolling back partial pins on failure across all attempted hosts).
   - **Exit code on pin/verify refusal always follows the operation's actual `started` (`r.mutated`) state** in `outcome.go`:
     - If `!started`: `*deploy.LockLostError` → exit **11**.
     - If `started` (e.g. after preview admission or WireGuard mesh reconciliation): `*deploy.LockLostError` → exit **1**.

3. **Confirmed image hold & recovery + explicit pin finalization before `Unlock` (`HoldVersionImages` & `RestoreVersionImages`)**:
   - `HoldVersionImages` runs **after** local build succeeds (and **after** `lock.PinCommit` succeeds!), uses bounded token-scoped hold tags (`<repo>:yoho-hold-<sha256(tag)[:12]>-<token[:8]>` when `token != ""`, else `<repo>:yoho-hold-<sha256(tag)[:12]>`, always ≤ 35 chars even for 128-char Versions), runs on `GuardedHost`, and **returns `(drop func(), uncertain bool, err error)`**:
     - If `readRelease` fails (read-only, no Docker mutation ran) or a prior check refuses (`uncertain == false`): drop any partial holds already created, unpin, and abort before shipping.
     - If `docker tag` itself fails non-zero (`uncertain == true`): `GuardedHost` retains `writers/$$`, so `apply` aborts before shipping and retains the pin (and partial holds) for operator inspection + `yoho lock release --force`.
   - `RestoreVersionImages` runs on `GuardedHost` and returns `bool` (`ok`: true only if no restore was needed OR every re-tag succeeded; false on any failure or `*LockLostError`).
   - `plan.Deploy` adds `PinCommit func(context.Context) error`, `OnIrreversible func()`, `OnCommitted func(server string)`, `OnImageRestore func(server string, ok bool)`, and `OnCandidateCleanup func(server string, ok bool)`:
     - `Compose.Deploy` / `Roles.Deploy` calls `OnIrreversible` before running any `release_command`, Proxy route switch, Service replacement, orphan container removal, or stale route removal.
     - `Compose.Deploy` calls `OnCommitted(server)` immediately after `c.finish` writes `release.json` and updates `current` (before post-commit firewall/hooks/tunnel/schedules).
     - `Compose.Deploy` reports `OnCandidateCleanup(server, ok)` from `removeCandidate` (default `true` when no candidate was created) and `OnImageRestore(server, ok)` from its failure recovery defer.
   - **Idempotent `finalizePin(ctx)` called BEFORE `apply.go`'s explicit `lock.Unlock` (line 664, prior to `applySchedules`) AND in the early-return `defer`**:
     - `allCommitted` is `true` when `!deployNeeded` OR every rollout Server reported `OnCommitted(server)` (so a post-commit Roles firewall, tunnel, or Scheduled Job error does not falsely retain the pin!).
     - If `allCommitted`: drop hold tags and call `lock.UnpinCommit(ctx)`.
     - Else (deploy failed before all Servers committed):
       - When `preRollout && deployNeeded`: if `!holdUncertain`, run `RestoreVersionImages` per host; drop hold tags **only** for hosts where restoration returned `true`.
       - When `!preRollout`: drop hold tags **only** for hosts where `OnImageRestore` confirmed `true`.
       - Call `lock.UnpinCommit(ctx)` **ONLY** if `!holdUncertain && !irreversible && allRestoredOK && allCleanupOK`! Otherwise retain `<lock>/committing` on disk so automatic takeover and `Unlock` stay blocked until operator inspection / `--force`.

### 4. Operation Status Ownership & Expiry (`status --operation`)

- Add `OperationID string` (`json:"operation_id,omitempty"`) to `deploy.LockInfo` AND line 3 of `<lock>/lease` (with `manual` as line 4).
- Both CLI (`a.acquireLock` via `operationID(ctx)`) and Gate (`internal/gate/operation.go` via `d.OperationID`) populate `LockInfo.OperationID`.
- **`internal/operation/operation.go` (`operation.Read`)** (single-Server):
  - When `r.State == "running"`, reads the **single atomic `<lock>/lease` file** alongside `date +%s` (one inode → `token`, `expires_at_unix`, `operation_id`, `manual` are guaranteed from the same lock generation):
  - `r.LockHeld` is `true` **only** when `lease` exists AND `manual == "0"` AND `operation_id == r.ID` (exact match, no empty-ID fallback) AND `(expires_at == 0 || server_now < expires_at)`.
  - An expired lock (even with `<lock>/committing`) reports `LockHeld: false` (`unknown`), while still blocking automatic takeover in `AcquireLock`.
- **`internal/cli/operation_status.go`** (Roles):
  - `ReadLock` reads the single atomic `<lock>/lease` file under `GateDir` (alongside `info.json`, `writers/` state, `committing`), returning `LeaseOperationID` and `LeaseManual` from the same atomic generation as `ExpiresAtUnix`.
  - Every host in `hosts` must succeed `deploy.ReadLock` AND satisfy `st.Held && !st.LeaseManual && st.LeaseOperationID == r.ID && !st.Expired()`.
  - `r.Outcome = "running"` and `r.LockHeld = true` **only** when **ALL** Servers hold `r.ID`'s unexpired lock (AND across all hosts). Otherwise `r.LockHeld = false` and `r.Outcome = "unknown"` (ADR 0017).

## Go API Changes (`internal/deploy/`, `internal/remote/`, `internal/build/`, `internal/transport/`, `internal/hooks/`, `internal/plan/`)

Clean cutover across all callers (no deprecated shims):

- `internal/remote/remote.go`:
  - Add `ReadOnly bool` to `remote.Cmd` (default `false`; read-only probes that may exit non-zero set `true`).
  - Add `UnwrapHost(h Host) Host` (checks `interface{ Unwrap() Host }`). Update the 3 `*remote.SSH` checks in `internal/build/build.go`, `internal/build/direct.go`, and `internal/transport/transport.go` to inspect `remote.UnwrapHost(h)`.
- `internal/build/build.go`: add `AttemptToken string` on `build.Options` (when set for local builds, builds to bounded `<repo>:yoho-try-<sha256(tag)[:12]>-<token[:8]>` and returns `AttemptRef` alongside final `Ref`).
- `internal/transport/transport.go` & `container.go`:
  - Add `ForceLoad bool` on `PushOptions` (set when `TTL > 0` in `auto` mode; skips `pussh` AND skips Apple `container` layer-pull so all shipping goes through guarded `load`).
  - Add `LocalRefs map[string]string` (final `Ref` → local attempt tag) on `PushOptions`: both Docker (`localIDs`, `save`, `load`) and Apple `container` (`pushContainer`) inspect/export `LocalRefs[ref]`, compare against final `Ref` on the Server, and load + retag `attemptRef` → `finalRef` + remove `attemptRef` inside `GuardedHost.Run`.
- `internal/hooks/hooks.go`: add `HasAny(dir string, names ...string) bool` and `LockedNames`.
- `internal/plan/plan.go`: add `PinCommit func(context.Context) error`, `OnIrreversible func()`, `OnCommitted func(server string)`, `OnImageRestore func(server string, ok bool)`, and `OnCandidateCleanup func(server string, ok bool)` on `plan.Deploy`.
- `internal/deploy/lock.go`:
  - `LockInfo`: add `OperationID string` (`json:"operation_id,omitempty"`) and `TTLSeconds int64` (`json:"ttl_seconds,omitempty"`). Add `(h LockInfo) Manual() bool`.
  - `LockStatus`: `{Held, Info, ServerNow, ExpiresAtUnix, LeaseOperationID, LeaseManual, ActiveWriter, InterruptedWriter, Committing}` with `Expired()` and `Remaining()`.
  - `ExpiredLock`: `{Server, Holder, ExpiredAtUnix, ServerNow}`.
  - `Lock`: `Unlock(ctx)`, `Verify(ctx, minHeadroom)`, `PinCommit(ctx)`, `UnpinCommit(ctx)`, `Guard(h)`, `GuardHosts(hosts)`, `Deadline()`, `Context(ctx)`.
  - `LockedError`: add `ServerNow`, `ExpiresAtUnix`, `ActiveWriter`, `InterruptedWriter`, `Committing`, `Remaining()`.
  - `LockLostError`: `{Server, Dir, Reason, Holder, TTLSeconds, ServerNow, ExpiresAtUnix}`.
  - `AcquireLock`, `AcquireLocks`, `AcquirePreviewLock`, `ReadLock`, `ReleaseLock`, `WriterGuardScript`.

## CLI, UI, Exit Codes, and Audit (`internal/cli/`)

1. **TTL resolution (`internal/cli/lock.go`)**:
   - `(a *app) lockTTL(info deploy.LockInfo) int64`:
     - Returns `0` for `ManualLockCommand`, `"service move"`, `"tunnel route"`, `"deploy --cutover"`, `"rollback --cutover"`, `"remove"`, `"preview down"`, `"preview prune"`, any command starting with `"backup "`, or whenever `a.dest.Runtime == "swarm"` or `a.dest.Migrate != nil`.
     - For `"deploy"` and `"preview up"`: returns `0` when `a.cfg.Registry != nil`, `a.cfg.Transport.Mode == "pussh"`, or `a.cfg.Builder.Location == "remote"`.
     - For commands that execute locked Hooks (`"deploy"`, `"rollback"`, `"secrets rotate"`, `"preview up"`): returns `0` when `!a.cfg.Hooks.Disabled && hooks.HasAny(a.hooksDir(), hooks.LockedNames...)`.
     - Otherwise returns `int64(a.cfg.ResolveLockTTL(a.dest) / time.Second)`.
   - `a.acquireLock` sets `info.Performer`, `info.OperationID = operationID(ctx)`, and `info.TTLSeconds = a.lockTTL(info)` (if unset).
   - When `lock.Replaced` is non-empty, `a.reportReplacedLocks(ctx, lock.Replaced)` logs a warning, emits `--json` `lock_expired_cleared`, and notes `cleared_expired_lock` in `auditRun.rec.Args`.
2. **Wait & Status display (`internal/cli/lock.go`)**:
   - `waitLock`: displays remaining expiry, active writer, committing, or interrupted writer; **fails fast** on `le.InterruptedWriter`.
   - `yoho lock status`: shows active expiry, expired-ready-for-takeover, active-writer, committing, or interrupted-writer status, with matching `--json` fields (`expires_at`, `ttl_seconds`, `expired`, `active_writer`, `interrupted_writer`, `committing`).
   - `--lock-wait` default stays `15m` (greater than default `10m` `lock_ttl`).
3. **Hints & Exit codes (`internal/cli/hint.go`, `internal/cli/outcome.go`)**:
   - `lockHint(le)`: tailored hints for `ActiveWriter`, `InterruptedWriter`, `Committing`, and active TTL expiry.
   - `hintFor` handles `*deploy.LockLostError`.
   - `mutationCode`: pre-mutation (`!started`) `*deploy.LockLostError` → exit **11**; post-mutation (`started`) `*deploy.LockLostError` → exit **1**.

## Testing Plan

1. **`internal/config/`**: default `10m`, global + per-Destination override, `"0"` override, `PreviewDestination` inheritance, validation bounds & fractional seconds, JSON Schema.
2. **`internal/build/` & `internal/transport/`**:
   - Bounded attempt-scoped local build tag (`yoho-try-<hash12>-<token8>`), including a 128-char Version tag staying ≤ 128 chars.
   - Both Docker and Apple `container` inspect `LocalRefs[ref]` (not final `Ref`), compare against final `Ref` on Server, bypass `pussh` & layer-pull when `ForceLoad: true`, and load + retag + remove attempt tag inside `GuardedHost`.
3. **`internal/deploy/`**:
   - Atomic staged publication (`lock.tmp-XXXXXX` → `mv`) and atomic retirement (`mv` → `lock.old-$$` → `rm -rf`), plus simulated interruption tests for both.
   - `writers/` strict completion tracking: clean exit `0` removes marker; active writer blocks takeover/unlock/`--force`; signaled child with surviving wrapper & non-zero mutating failure retain marker (`held_interrupted`); `ReadOnly: true` probe returning exit `1` leaves no marker.
   - Mutation-boundary `PinCommit` / `UnpinCommit`:
     - All-host Roles `PinCommit` rolls back earlier pins on failure (both lost-reply-then-reconnect AND persistent disconnect reporting unconfirmed host cleanup).
     - Rollback with all Services stopped and zero runtime changes still pins before `finish` (`release.json` + `current`).
     - Expiry ticking during ship, rollout, or `finish` after pin does not break commit and blocks takeover (`held_committing`).
     - `apply` finalizes pin BEFORE its explicit `Unlock` prior to `applySchedules` (and unpins on `releaseCommitted` even if a later tunnel step fails).
     - Failure BEFORE irreversible steps with confirmed `RestoreVersionImages` unpins and unlocks cleanly; failure AFTER any irreversible step (`committed == false`) OR unconfirmed restore retains `committing` on disk.
   - Concurrent takeover race, `GuardedHost` (`Sudo: false` & `true`, `Run`/`Output`/`WriteFile`, `context.WithoutCancel`), token-checked `Unlock`, gate-protected `Verify`, `ReleaseLock` never breaking `GateDir`.
   - `HoldVersionImages` bounded tag (≤ 35 chars, including 128-char Version) returning `(drop, err)` so hold failure aborts before shipping + `RestoreVersionImages` returning `bool` + `OnImageRestore`.
   - Exemptions (`ManualLockCommand`, legacy lock without `lease`), symlink safety, multi-Server `AcquireLocks`.
4. **`internal/operation/` & `internal/cli/`**:
   - `operation.Read` and Roles `status --operation`: single-generation `lease` read; exact `OperationID` + `!Manual` + `!Expired` on **all** hosts → `running`; expired lock (even with `committing`) / staggered expiry / takeover / manual lock → `unknown`.
   - `--lock-wait`: auto-takes over expired lock with empty `writers/`; fails fast on `InterruptedWriter`.
   - `apply`: lock loss before any mutation (`!started`) → exit **11**; lock loss after preview admission, WireGuard mesh reconciliation, or `--skip-build` after earlier mutation (`started == true`) → exit **1**; retains hold tags and commit pin whenever recovery is skipped or unconfirmed.
   - TTL scope matrix tests covering every command & exemption.
   - `yoho lock status` formatting for all states.

## Documentation & Release Plan

- `docs/decisions.md`, `docs/site/zero-downtime.md`, `docs/site/configuration.md`, `docs/site/cli.md`.
- Release `v0.13.0`: `docs/releases/v0.13.0.md` (with Upgrade Notes verified by `scripts/check-release-notes.sh --tag v0.13.0`), full build/vet/test + `azure-sol-review`, commit, tag `v0.13.0`, push.

## Review log

### Rounds 1–6 (`azure-sol-review`, session `01a266f8-01fc-75a2-9aa0-4cc1cff730f1`)
All 28 findings from Rounds 1–6 accepted and incorporated.

### Round 7 (`azure-sol-review`, session `01a266f8-01fc-75a2-9aa0-4cc1cff730f1`)
All 4 findings verified and accepted:
1. **[P1] Protect Version tag publication through commit or recovery** → moved `lock.PinCommit` to the single mutation boundary right before `HoldVersionImages` / shipping (or before rollout/`finish` for `--skip-build`, `rollback`, `secrets rotate`), keeping ownership through commit or confirmed pre-irreversible `RestoreVersionImages`.
2. **[P2] Roll back partial Roles pin acquisition before rollout starts** → all-host `PinCommit` unwinds pins on hosts `0..k` (including host `k` on uncertain/lost reply) via `context.WithoutCancel` whenever admission fails.
3. **[P2] Pin the Release metadata commit even when no runtime change triggers an earlier pin** → mutation-boundary pin + `Compose.finish` pin guard guarantee `release.json` and `current` are always pinned even when all Services are stopped.
4. **[P2] Carry attempt references through image inspection and transport selection** → both Docker and Apple `container` inspect and export `LocalRefs[ref]` (comparing against final `Ref` on Server), and `ForceLoad: true` bypasses both `pussh` and Apple `container` layer-pull when `TTL > 0`.

### Round 8 (`azure-sol-review`, session `01a266f8-01fc-75a2-9aa0-4cc1cff730f1`)
All 4 findings verified and accepted:
1. **[P1] Finalize the pin before `apply` unlocks** → idempotent `finalizePin(ctx)` called before `apply.go`'s explicit `Unlock` (prior to `applySchedules`) AND in defer, keyed on `releaseCommitted` (not `err == nil`) or `(!irreversible && allRestoredOK)`.
2. **[P1] Require a confirmed image hold before replacing a recoverable Version tag** → `HoldVersionImages` returns `(drop func(), err error)` and aborts before shipping if holding fails on any Server.
3. **[P2] Specify what happens when admission rollback cannot reach a Server** → `PinCommit` reports exact host names with unconfirmed unwind cleanup and instructs `yoho lock release --force` once reachable (tested for both lost-reply reconnect and persistent disconnect).
4. **[P2] Keep temporary image tags within Docker's length limit** → bounded `yoho-try-<sha256(tag)[:12]>-<token8>` and `yoho-hold-<sha256(tag)[:12]>-<token8>` tag names (always ≤ 35 chars, safe for 128-char Versions).

### Round 9 (`azure-sol-review`, session `01a2670a-f124-7d90-8130-c5ec1e55eb1a`)
**No remaining P1s.** All 3 P2 lifecycle consistency items verified and incorporated:
1. **[P2] Record Release commit at the actual commit point** → added `plan.Deploy.OnCommitted(server)` fired immediately after `c.finish` (`release.json` + `current`), so post-commit Roles firewall/tunnel/schedule errors still unpin committed Servers.
2. **[P2] Make hold-failure cleanup agree with the writer-marker rule** → `HoldVersionImages` distinguishes read-only/pre-tag failures (`uncertain=false`, safe to unpin) from non-zero `docker tag` failures (`uncertain=true`, retains pin & `writers/$$` for inspection/`--force`).
3. **[P2] Require confirmed candidate cleanup in `finalizePin`** → added `plan.Deploy.OnCandidateCleanup(server, ok)`; `finalizePin` unpins on pre-irreversible failure only when `!holdUncertain && !irreversible && allRestoredOK && allCleanupOK`.

### Implementation reviews (`azure-sol-review`, session `01a2670a-f124-7d90-8130-c5ec1e55eb1a`)
All implementation findings resolved and verified:
- Exempted real backup/restore lock commands (`backup`, `restore`, `backup *`, `restore *`), `app start`, `db promote`, WireGuard mesh Destinations (both single-Server and Roles), and `builder.location: server`.
- Forwarded `remote.Dialer` through `GuardedHost` (`guardedDialHost`) and unwrapped in `remote.Dial` / `servicecheck.go`.
- Made child `sh -c` the sole gate-serialized admission point (revalidates token+lease under `GateDir`, atomically publishes wrapper PID + child PID into `writers/<wpid>`, leaves zero writer marker on exit 86 refusal, preserves runtime `id -u == 0` check for `sudo`, retries `wait` on trapped signals).
- Added atomic `Lock.BeginRecovery` (honoring caller context, verifying `writers/` empty under `GateDir`, rotating `<lock>/lease` token via `mv -f` to fence late forward writers) across `apply.go` preRollout recovery, `Compose.Deploy`/`Compose.Rollback` `restoreRelease`, `RestoreVersionImages`, failed-start candidate discovery, and `removeCandidate`.
- Marked plain-Service `readiness`, `serviceCheck`, and `schedule.Install` read-only probes `ReadOnly: true`; required complete `snapshotRelease` before rewriting an existing Release; routed `transport.Preview` with `ForceLoad` matching execution; registered attempt-tag cleanup before `build.Images`; preserved partial holds when `holdUncertain` is set.
