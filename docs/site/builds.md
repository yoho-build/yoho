# Builds & image transport

## Where images are built

`builder.location`:

- `local` (default): your machine.
- `remote`: a dedicated build Server (`builder.remote: user@host`). See [Remote builds](#remote-builds).
- `server`: sync the build inputs to the Destination's Server and build there with `docker build`. See [Server builds](#server-builds). Needs `rsync` on the Server; `yoho setup` installs it, and deploy fails with a hint if it is missing.

## Remote builds

With `builder.location: remote`, the build runs on the Builder, and by default the images stream from the Builder straight to the Servers, so they never cross your connection. `builder.direct` controls this:

- `auto` (default): direct when it can work, otherwise images come back to your machine and ship from there as with `location: local`. The Build step prints which path it took and why.
- `true`: always direct; the deploy fails when the Builder cannot reach a Server.
- `false`: always through your machine.

Direct shipping needs:

- One platform: the Servers' platform, or a `builder.platforms` with one entry. A multi-platform build ships from your machine.
- `transport.mode` `auto` or `load`. `pussh` and `registry` ship from your machine.
- A Builder whose own Docker runs that platform (`docker info` on the Builder): the Builder's Docker driver does not cross-build, so an amd64 Builder building for arm64 Servers ships from your machine.
- No `cache_to` other than `type=inline`: the Builder's Docker driver cannot export build cache.
- SSH from the Builder to every Server that works without a prompt: the Builder's user needs its own key authorized on each Server and a `known_hosts` entry for each one. Yoho never copies keys or accepts host keys for the Builder; it probes with `ssh -o BatchMode=yes -o StrictHostKeyChecking=yes <server> true` before the build. Yoho resolves the Server's `ssh` value through your own `ssh -G` first, so a `Host` alias from your `~/.ssh/config` reaches the Builder as the real `user@host` and port. When the alias uses `ProxyJump` or `ProxyCommand`, or `ssh -G` fails, the Builder gets the value as written and must resolve it itself. Servers reached through a [Cloudflare Tunnel](cloudflare-tunnel.md) ship from your machine.

```yaml
builder:
  location: remote
  remote: build@10.0.0.2
  direct: auto # default
```

`yoho builder check` probes every Server of the Destination from the Builder and prints a table of SERVER, HOP TARGET (the `user@host:port` the Builder connects to) and RESULT. For each Server that fails it prints the commands to fix it, with your real values filled in. You run them; Yoho never creates, copies or installs keys on the Builder or a Server:

```sh
# 1. a key on the Builder, if it has none
ssh build@10.0.0.2 'mkdir -p -m 700 ~/.ssh && { test -f ~/.ssh/id_ed25519 || ssh-keygen -t ed25519 -N "" -f ~/.ssh/id_ed25519; }'
# 2. authorize it on the Server
ssh build@10.0.0.2 'cat ~/.ssh/id_ed25519.pub' | ssh hostinger 'mkdir -p ~/.ssh && cat >> ~/.ssh/authorized_keys'
# 3. compare the Server's host key with the one you trust (ssh-keygen -l -F HOST), then add it
ssh build@10.0.0.2 'ssh-keyscan -p 22 203.0.113.9 >> ~/.ssh/known_hosts'
```

Then run `yoho builder check` again. It exits non-zero while any Server fails, and supports `--json`. Servers behind a Cloudflare Tunnel cannot use direct ship. A deploy that falls back prints `run \`yoho builder check\` for setup steps`.

On the direct path Yoho builds with the Builder's own Docker through a docker context named `yoho-remote-<hash>-d` (`docker context ls`), so the image stays in that Docker. It then runs `docker save | gzip -1 | ssh <server> docker load` on the Builder (`zstd -1 -T0` and `zstd -dc` instead of gzip when both the Builder and the Server have `zstd` installed), once per Server, in parallel, and skips Servers that already have the same image. The Ship step reports per Server `web via direct, 412.0 MB in 38s (10.8 MB/s)`, and `--json` adds the same in `transfers`. The fallback path builds with a `docker-container` buildx builder (`yoho-remote-<hash>`) and `--load`s the image to your machine first.

Build secrets travel as before, through BuildKit's session from your machine; nothing secret reaches the Builder's shell or the Server. Built images accumulate in the Builder's Docker; prune them there (`docker image prune`) like on any build host.

## Server builds

With `builder.location: server`, Yoho rsyncs only what Docker would use (ADR 0009):

- every build context and local `additional_contexts` entry, filtered by its ignore file, as BuildKit chooses it: `<Dockerfile>.dockerignore` next to the Dockerfile, else `<context>/.dockerignore` (patterns are relative to the context);
- minus what git ignores (`builder.gitignore`, on by default) and, always, `.git` and `.yoho/secrets*` at any depth;
- plus every Dockerfile, ignore file in use and file-backed build secret, even when ignored.

The transfer root is the deepest directory holding the Yoho file's directory and every input. When the inputs sit outside the Yoho file's directory, the root widens up to, at most, the git work tree; outside git, inputs must stay inside the Yoho file's directory. Files in the root that no context uses are excluded, so a sibling app with thousands of files costs one exclude line. The build step prints the root and the number and size of the files that ship.

A bun, pnpm, npm or yarn workspace monorepo builds from the repo root, as with Kamal's `builder.context`:

```yaml
# apps/shop/web/compose.yaml, next to apps/shop/web/yoho.yml
services:
  web:
    build:
      context: ../../..                 # repo root
      dockerfile: apps/shop/web/Dockerfile
```

Keep the context small with an ignore file next to the Dockerfile, so it applies to this build only:

```text
# apps/shop/web/Dockerfile.dockerignore, relative to the context (repo root)
*
!package.json
!bun.lock
!packages/ui/**
!apps/shop/web/**
apps/shop/web/.env*
```

Without an ignore file, everything under the context that git does not ignore ships, and `yoho config check` warns. It also warns when a file secret sits inside a context and no ignore file excludes it, because Docker would add it to the context too.

- `builder.gitignore: false` ships git-ignored files, for builds that need generated code or vendored artifacts. The dockerignore, `builder.exclude`, `.git` and `.yoho/secrets*` rules still apply.
- `builder.exclude` adds rsync patterns, relative to the transfer root. When a build widens, re-root them: `node_modules` matches at any depth either way, but `/dist` becomes `/apps/shop/web/dist`. Widening also causes one full transfer.
- `oci-layout://` additional contexts are not supported on the Server; use `builder.location: local` or `remote`. `docker-image://` and URLs pass through.
- Two kept files whose paths differ only by case fail the build, because a case-insensitive Mac volume holds only one of them.

The Version still comes from git (see [Transport](#transport)), so it does not change for git-ignored files shipped with `builder.gitignore: false`, files a `pre-build` hook writes, or uncommitted changes inside submodules. Commit those inputs or pass `--version` to get a distinct Version.

## Local engine

`builder.engine: auto` uses Apple `container` on Apple silicon Macs when installed and its system service is running, else Docker. Set `docker` or `container` to force one. Apple container requires macOS 26 or later; AMD64 builds use Rosetta 2 in the ARM64 builder VM.

```sh
yoho builder status   # which engine Yoho will use and Apple container state
yoho builder setup    # install/upgrade Apple container, Rosetta, builder VM; smoke-test a linux/amd64 build (-y: no prompts)
```

If Apple container is older than the latest release, `yoho builder status` and builds that use it print `run yoho builder setup to upgrade (needs sudo)`; the build check runs at most once a day, skips quietly when the network fails, and stays off when `YOHO_NO_UPDATE_CHECK=1`.

## Cross-builds

Servers are usually amd64. `builder.platforms` defaults to the Server's architecture, so an Apple silicon laptop produces `linux/amd64` images through Rosetta. Yoho passes `--platform linux/amd64` to `container build`; no local Docker daemon is needed.

```yaml
builder:
  location: local
  engine: container
  platforms: [linux/amd64] # optional: detected from the Server by default
transport:
  mode: auto # layer-aware pull over SSH tunnel; use load for full archive
```

For manual setup, install Rosetta with `softwareupdate --install-rosetta --agree-to-license` and start the service with `container system start`, or use `yoho builder setup` above. Rosetta translates AMD64 Linux user-space binaries, not the kernel. Native dependencies may require compatibility testing; use a remote AMD64 Builder if they cannot run under Rosetta.

Override build targets with `platforms: [linux/arm64, linux/amd64]`. The image shipped is selected by the Server's architecture, not list order; the list must include that architecture. All Servers in a Destination must currently share an architecture; use separate Destinations for mixed-architecture Servers.

To verify the local build path from a Yoho checkout (no Docker or SSH Server required):

```sh
YOHO_E2E=1 go test ./internal/build -run '^TestE2EContainerAMD64Build$' -v -count=1
```

This builds an AMD64 image with a build secret, checks its architecture, runs it under Rosetta, and removes the test image. For build + SSH transport verification, run `YOHO_E2E=1 YOHO_E2E_SSH=user@amd64-server go test ./internal/transport -run '^TestE2EContainerPush$' -v -count=1`.

## Refreshing base images

```sh
yoho deploy --refresh --scan
# Or review and confirm the plan first:
yoho apply --refresh --scan
```

`--refresh` pulls newer base images and rebuilds without layer cache, even when the git SHA (Version) is unchanged. It supports compose Destinations with local, remote and Server Builders and both build engines. On Swarm, change the Version instead; `--refresh` is refused. Compose `build.pull` and `build.no_cache` still apply without this flag. `--refresh` cannot be combined with `--skip-build`.

Only Services with `build:` are refreshed; an App with none is an error. Image-only Services, including Stateful Services such as `postgres:17`, are not pulled or recreated by refresh alone; bump their image tags explicitly to upgrade them. A Stateful or non-proxied Service with its own `build:` is rebuilt and replaced stop-first; `apply` shows that downtime in the plan.

The Release records `refreshed: true`, and `yoho releases` shows a short `refreshed` marker. A same-Version refresh replaces that Version's Release record and image IDs. Failed attempts retain the previous record and restore its image tags; after a successful refresh, rollback goes to a prior Version, not the image that previously used the refreshed Version's tag. Use a distinct `--version` when you need to retain both builds as rollback targets.

`--scan` optionally runs Trivy (preferred) or Grype after building and before rollout. It reports fixed High and Critical vulnerabilities per built image. Findings, a missing scanner (install `trivy` or `grype`), and scanner failures warn but never block deployment. Docker images are scanned from the local Docker store; Apple container images are exported to a temporary OCI archive for scanning. Exports and scans select the Server platform, including cross-builds. Server builds print `scan skipped: images are built on the Server`. Direct remote builds also skip scanning because their images remain on the Builder; use `builder.direct: false` to load them locally and scan. Scanning does not run when `--skip-build` skips the build or `apply` has no changes to apply.

For a weekly refresh, run from CI or an operator machine that has the App checkout, Yoho, SSH access and secret providers configured. For example, on that machine (replace the paths):

```text
0 4 * * 0 cd /srv/checkouts/shop && /usr/local/bin/yoho deploy --refresh --scan >> /var/log/shop-refresh.log 2>&1
```

Give the job the same PATH and noninteractive provider access as your normal deploys. Monitor its output and deploy failures. Yoho Scheduled Jobs currently run Backups only ([ADR 0003](https://github.com/yoho-build/yoho/blob/main/docs/adr/0003-no-resident-daemon-by-default.md)); this refresh recipe runs from CI or your machine, not as a Scheduled Job on the Server.

## Build secrets

`builder.secrets: [NPM_TOKEN]` passes `--secret id=NPM_TOKEN,env=NPM_TOKEN`; use `RUN --mount=type=secret,id=NPM_TOKEN` in the Dockerfile.

## Transport

Apple container images use layer-aware pull over an SSH reverse tunnel (`layers`) by default under `transport.mode: auto`: Yoho exports the OCI layout once via `container image save --platform <Server platform>`, serves it from an ephemeral loopback OCI Distribution v2 HTTP server on your machine, opens a dynamic SSH reverse forward (`ssh -O forward -R 127.0.0.1:0:...`) over the existing ControlMaster, and runs `docker pull` on the Server. Docker skips every layer digest already present on the Server (working on both containerd and classic `overlay2` stores, as a non-root deploy user, with no local Docker daemon or registry). If SSH reverse forwarding or loopback pull fails — or when `transport.mode: load` is set explicitly — Yoho falls back automatically to streaming the already-exported archive into `docker load`. Explicit `pussh` or `registry` transport is not supported for Apple container images; use `builder.engine: docker` for those modes.

Remote builds with `builder.direct` ship from the Builder; see [Remote builds](#remote-builds). Everything else ships from your machine.

For Docker-built images, `transport.mode: auto` tries, in order:

1. `pussh`: layer-diff push over SSH (unregistry style); needs Docker's containerd image store on the Server (`yoho setup` can enable it).
2. `load`: `docker save | ssh docker load`.
3. `registry`: configure `registry:`.

Image tag is the Version (git SHA, or `_uncommitted_<8 hex>` from a hash of the uncommitted content, with a warning). Use `yoho deploy --version V` to override, `--skip-build` to reuse built images.


Auto fallbacks print a one-line reason and hint even without `-v`. With `--json`, the same decision is a `transport` event containing `host`, `mode`, `reason` and `hint`. For example, a missing Server containerd image store selects `load` and suggests `yoho setup --containerd-image-store` (restarts Docker). Other reasons include a missing local pussh plugin, no SSH target, failed Docker inspection, a failed pussh transfer, failed SSH reverse forwarding on Apple container, an older Gate, or a failed load followed by registry fallback. Plans show the expected path; transfer failures can change it during apply/deploy. Remote Builder direct selection is finalized after its checks.

For Gate (`access: scoped`) deploys under `transport.mode: auto`, Yoho uses layer-aware uploads (`layers`) whenever the Server runs Docker's containerd image store with an updated Gate (`yoho access install`): the client exports the OCI layout locally, asks the Gate's `blobs` verb which layer digests are already present in **this App Destination's** owned images (never exposing or reusing blobs from other Apps), and streams only the metadata plus missing layers with `partial_archive: true`. The Gate verifies every uploaded blob's SHA-256 and reconstructs the complete OCI layout into `docker load` under the per-App upload lock. Older Gates, non-containerd Servers, legacy Docker ≤ 24 clients, and `transport.mode: load` fall back automatically to a full archive; `transport.mode: registry` remains available as well. Gate builds require Docker (`builder.engine: docker`). Unchanged whole images are skipped on all paths. Direct Builders still stream full gzip/zstd archives.

## Transport benchmark

Run `test/bench/transport.sh` from a checkout against an **idle, disposable Linux Server**. It creates a 496 MiB random base layer and changes a separate 4 MiB random layer for the warm deploy (~500 MiB total). Each mode gets fresh base bytes, so a previous mode does not warm its cache. No global image pruning or daemon configuration changes are performed. It retains only logs/CSV locally, and leaves its App, Releases and images on the Server and Builder for inspection. Remove only those benchmark resources afterwards.

Prerequisites: the built Yoho binary on PATH (or an absolute `YOHO` path), Docker 28+ (`save --platform`), SSH alias with operator access to the Server, and a running Docker daemon there. Run setup separately. Pussh needs its local plugin and the Server containerd image store; it is forced in the benchmark so a failure cannot silently measure load. Apple container needs macOS and its running service. Direct needs a Builder on the Server's platform, with trusted SSH access to the Server (`yoho builder check`); it is forced too. For Gate, first provision scoped access for App `transport-bench`, Destination `production`, Service `web`, through a restricted SSH alias with a deploy grant. Use a policy allowing the image and archive size (at least 600 MiB). Set `BENCH_APP` if that disposable App has another name.

```sh
go build -o /tmp/yoho-transport-bench ./cmd/yoho
YOHO=/tmp/yoho-transport-bench \
BENCH_SSH=bench-server BENCH_INTERFACE=eth0 \
BENCH_BUILDER=bench-builder BENCH_GATE_SSH=bench-member \
  test/bench/transport.sh
# A subset, or a different Server architecture:
BENCH_SSH=bench-server BENCH_INTERFACE=eth0 \
BENCH_PLATFORM=linux/arm64 BENCH_MODES='pussh gzip zstd' \
  test/bench/transport.sh
```

Optional paths without their prerequisites are marked SKIP; a failed enabled path stops the benchmark. `BENCH_OUTPUT` overrides the default `qa/transport-bench-<timestamp>` results directory. Use simple SSH aliases (ports/keys in ssh config). `BENCH_GATE_SSH` is the restricted alias; byte counters are read through the operator's `BENCH_SSH` connection to the same Server. Disable shell-history/audit wrappers that expose secrets; this fixture needs no secret values.

`results.csv` records cold and warm Server interface RX-byte deltas and wall seconds. These are network bytes including SSH/control overhead, **not** compressed payload bytes; use an idle interface to avoid unrelated traffic. It reads Linux sysfs counters rather than guessing pussh bytes from its output. Deploy paths include build and rollout in wall time; logs retain Yoho's Ship timings where available. The gzip/zstd baselines prebuild/export and time compression + transfer + load; zstd is a manual save/load baseline (operator Yoho load currently uses gzip). Direct automatically chooses zstd only if present at both ends; record the codec and versions alongside results. Wall seconds have one-second resolution. Review the logs, and compare warm bytes with 8 MiB (twice the changed layer size) to evaluate the layer-diff target; full archive paths are expected to exceed it.

Results to be filled by the orchestrator after running the benchmark; no Docker/SSH measurements were run in the implementation sandbox:

| Path | Cold bytes | Cold wall seconds | Warm bytes | Warm wall seconds | Notes |
| --- | ---: | ---: | ---: | ---: | --- |
| Docker pussh | pending | pending | pending | pending | layer diff |
| save/load gzip | pending | pending | pending | pending | full archive baseline |
| save/load zstd | pending | pending | pending | pending | full archive baseline |
| Apple container | pending | pending | pending | pending | layer-aware pull over SSH tunnel (`auto`) |
| direct Builder | pending | pending | pending | pending | record gzip/zstd |
| Gate | pending | pending | pending | pending | layer-aware App-scoped upload (`auto`) |
