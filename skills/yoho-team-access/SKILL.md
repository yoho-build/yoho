---
name: yoho-team-access
description: Share one Yoho App Destination on a shared Server with teammates and CI through the Gate (scoped access, ADR 0011), without giving them shell, Docker or other Apps. Use when the user wants a teammate or GitHub Actions / GitLab CI to deploy, roll back, read logs or open `yoho ui` for one App, asks about `yoho access`, `access: scoped`, `yoho-gate`, Member keys, the Gate refusing a compose file, or reaching a home Server without a public IP through Cloudflare Tunnel.
---

# Sharing one App with a team

Playbook for scoped access. It assumes the `yoho` skill for general commands; `docs/site/team-access.md` (yohobuild.com/team-access) is the full reference, including the policy list and the `limits` table.

Terms: the **operator** has full SSH to the Server. A **Member** is a teammate or CI job with a restricted key for the `yoho-gate` Unix user, or, on a tsnet or tailnet Gate, a Tailscale login or tag. The **Gate** (`yoho gate`) is the forced command that serves fixed verbs for one App Destination: `deploy`, `plan` (read-only, needs the `deploy` grant), `rollback`, `releases`, `ps`, `logs`, `stats`, `dash`. There is no `exec` and no verb that changes access.

Ground rules:

- Ask before every change to the Server, CI secrets or Cloudflare.
- Never print, echo or paste private keys, secret values or Cloudflare service token secrets into the chat, argv or logs. Pass them through files or stdin (`gh secret set NAME < file`).
- Do not weaken the Gate to make a deploy pass. When it refuses a compose file, change the compose file or ask the operator to raise a limit.
- Tell the user plainly: granting `deploy` lets the Member ship code that runs with that App's secrets. Other Apps stay out of reach.

## 1. Which side is the user on?

- Has full SSH to the Server and wants to share → **Operator** (section 2).
- Was given access, or is wiring CI → **Member** (section 3).
- The Server has no public IP → also section 4.

Check with `yoho access ls -d DEST` (operator path) or `YOHO_ACCESS=scoped yoho releases -d DEST` (Member path).

## 2. Operator: set up once

Needs root or passwordless sudo on the Server, and a Yoho binary from a release (`make dist` for a dev build). From the App's repository:

```sh
yoho deploy -d production                  # the App Destination must exist
yoho access install --network public -d production   # key-based Gate: yoho-gate user, sudoers, /usr/local/bin/yoho, /etc/yoho/gate.json
yoho access secrets push -d production     # secrets + Proxy/Registry settings for scoped deploys
yoho access add alice --verbs all -d production        # or read, or deploy,rollback,releases
yoho access key add alice alice.pub -d production
yoho access ls -d production
```

tsnet Gate (recommended for teams on Tailscale, and the default for a first `access install` on a Server with systemd; ADR 0023, `docs/site/access-tailscale.md`). The Gate is its own tailnet node: no Gate user, sudoers, sshd change or tailscaled on the Server; Members need no SSH key and no `known_hosts`:

```sh
yoho access install --network tsnet --tailscale-auth-key-file ./gate.authkey -d production   # or omit the key: install prints a login URL and waits
yoho access add alice --verbs all --tailscale alice@example.com -d production
yoho access add ci --verbs deploy,releases,rollback --tailscale-tag tag:yoho-ci -d production
yoho doctor -d production                                # unit, state dir, node login, tag, key expiry, port
```

Install writes the root systemd unit `yoho-gate-tsnet.service` (`yoho gate serve`, `KillMode=process`, `Restart=always`), an embedded Tailscale node `yoho-gate-<server>` (`--tsnet-hostname` or `gate_tsnet_hostname`) tagged `tag:yoho-gate` (`--tailscale-advertise-tag`, never empty), state in `/var/lib/yoho-gate-tsnet` (root 0700), listening on tailnet port 7022 only (`--tsnet-port`); `--tailscale-control-url` for headscale; `--tsnet-login-timeout` (10m). The auth key comes only from the global `--tailscale-auth-key-file`, goes over stdin to `/etc/yoho/gate-tsnet.authkey` (0600) and is removed once the node is up; never put it in argv or chat. The tailnet policy needs `tagOwners` for `tag:yoho-gate` and `tag:yoho-ci` and a grant `{"src": [logins, "tag:yoho-ci"], "dst": ["tag:yoho-gate"], "ip": ["tcp:7022"]}`; install prints it. Members set `gate_network: tsnet` (optional `gate_tsnet_hostname`, or `gate_address` when MagicDNS is off or the port differs); the CLI always dials through its own embedded node `yoho-member-<host>`, a separate tailnet device (`TS_AUTHKEY`, `--tailscale-auth-key-file`, or a login URL once; `gate_tsnet_control_url` or `TS_CONTROL_URL` for headscale), so the grant must allow `tag:yoho-gate:7022` from the Members' users and `tag:yoho-ci`. Install switches `gate.json` to tsnet only after the node serves with its tag; until then the old Gate keeps working. Switching away (`--network public|tailscale`) removes the unit and key file and keeps the node state unless `--purge-tsnet-state`; switching to tsnet removes the sudoers rule, keys command and tailnet sshd drop-in but keeps `yoho-gate` and its `authorized_keys`. Refusals: the Gate's own node, a peer with neither login nor tags, no Member or several Members match, more than 32 connections ("busy"). A yoho built with `-tags notsnet` cannot use tsnet.

OpenSSH tailnet Gate (`--network tailscale`; ADR 0022; the first-install default only on a Server without systemd that is logged in to a tailnet):

```sh
yoho access install --network tailscale -d production
yoho access add alice --verbs all --tailscale alice@example.com -d production
yoho access add ci --verbs deploy,releases,rollback --tailscale-tag tag:yoho-ci -d production
yoho doctor -d production                                # tailscaled, Tailscale SSH off, keys command, sshd -T
```

OpenSSH serves `yoho-gate` only to tailnet peers on tailnet addresses (Match drop-in `/etc/ssh/sshd_config.d/yoho-gate.conf`: ForceCommand `yoho gate --via tailscale`, forwarding off, `AuthorizedKeysCommand /etc/yoho/gate-keys` accepting any key) and denies it elsewhere; needs OpenSSH 8.2+ with `Include /etc/ssh/sshd_config.d/*.conf`. Tailscale SSH must be confirmed off (`tailscale set --ssh=false`); with it on or unknown, install, doctor and the Gate refuse. The tailnet policy needs a plain grant `{"src": [logins, "tag:yoho-ci"], "dst": ["tag:yoho-server"], "ip": ["tcp:22"]}`, not an ssh rule; install prints it. Members set `gate_network: tailscale` and `gate_address: <server>.ts.net`; any SSH key works (the CLI offers only its own key `tailnet-gate_ed25519`, with `-i` and `-o IdentitiesOnly=yes`). A public Gate may keep Tailscale SSH on, but the Tailscale SSH policy must not allow `yoho-gate` (`autogroup:nonroot` includes it); install and doctor warn; the Gate's tailscaled-ancestry check is best-effort and bypassable. Rerunning `access add` for an existing Member keeps its verbs unless `--verbs` is given. Rerunning install keeps the recorded network; switching warns about Members without a credential in the new mode. CI uses `tailscale/github-action` with an OAuth client limited to `tag:yoho-ci`. Refusals: not from the tailnet, tailscaled cannot identify the peer (fails closed), no Member or several Members match.

- After `yoho secrets rotate` (or adding a secret or Proxy hostname), rerun `access secrets push` so Members pick up the new generation.
- Rerun `access install` after upgrading Yoho; the Gate and Member CLIs must speak the same protocol.
- Limits (ports, memory, CPU, replicas, upload size, registries pulled with the Server's login) live in `<root>/apps/<app>/<dest>/access/settings.json` under `limits`; edit as root. `secrets push` keeps them.
- Revoke: `yoho access rm alice` (verbs) and `yoho access key rm alice` (keys); effective on the next connection.
- Audit: `yoho access audit -n 50 -d production`.

## 3. Member: daily use

Set `access: scoped` on the Destination in the shared Yoho file, or `YOHO_ACCESS=scoped` just for this shell. The CLI connects as `yoho-gate@<host>` with the Member's own key (with `gate_network: tsnet`, to the Gate's node on tailnet port 7022, no key).

```sh
yoho deploy -d production
yoho releases -d production
yoho rollback <version> -d production     # only Releases the Gate deployed
yoho app logs web -n 200 -d production
yoho app ps -d production; yoho app stats --no-stream -d production
yoho ui -d production                     # or yoho tui
```

`yoho plan` goes through the Gate: it applies the Gate's limits as a scoped deploy does, so it shows no changes right after a Gate deploy (an older Gate answers `the Server's Gate cannot plan`; the operator runs `yoho access install`). `setup`, `apply`, `proxy`, `tunnel`, `backup`, `schedule`, `app exec` and `secrets` are operator-only and fail before connecting.

Builds run on the Member's machine with Docker (`builder.location: local`, `builder.engine: docker` on Macs where Apple `container` is the default).

### CI (GitHub Actions)

On a tsnet Gate, skip keys entirely: store a Tailscale OAuth client secret (`auth_keys` write, limited to `tag:yoho-ci`) or an ephemeral tagged auth key as `TS_OAUTH_SECRET`, add the Member with `--tailscale-tag tag:yoho-ci`, install Yoho in the job and run `yoho deploy -d production` with `env: {TS_AUTHKEY: ${{ secrets.TS_OAUTH_SECRET }}, YOHO_ACCESS: scoped}`. The CLI's node is ephemeral (`yoho-ci`, in-memory state; tags from `YOHO_TSNET_TAGS`, default `tag:yoho-ci`). Example in `docs/site/access-tailscale.md`. The rest of this section is for a key-based Gate.

```sh
ssh-keygen -t ed25519 -N '' -C ci-github -f ci-github
yoho access add ci-github --verbs deploy,releases,rollback -d production   # operator
yoho access key add ci-github ci-github.pub -d production                  # operator
gh secret set YOHO_GATE_KEY -R OWNER/REPO < ci-github                      # value on stdin
rm ci-github ci-github.pub
```

Use the reusable workflow rather than hand-writing the steps. It installs a checksum- and attestation-verified Yoho, writes the key to a temp file (removed at the end), pins the host key, runs `yoho releases`, `yoho deploy`, `yoho releases`, optionally curls `verify-url`, and on failure prints the previous version and the `yoho rollback` command in the job summary.

```yaml
jobs:
  deploy:
    uses: yoho-build/yoho/.github/workflows/deploy.yml@v0.2.0
    with:
      working-directory: .
      destination: production
      ssh-host: 203.0.113.10
      ssh-known-hosts: ${{ vars.SERVER_KNOWN_HOSTS }}   # from: ssh-keyscan -t ed25519 HOST
      verify-url: https://app.example.com/up
    secrets:
      ssh-private-key: ${{ secrets.YOHO_GATE_KEY }}
```

Other inputs: `access` (`scoped` default, `operator`), `config` (`-c` file), `yoho-version`, `runs-on` (JSON), `environment`, `ssh-alias`. Cloudflare secrets: `cloudflare-service-token-id` and `-secret`.

Checks before you wire it:
- Yoho connects as `yoho-gate@<host of servers.*.ssh>`. If `servers.*.ssh` is an ssh config alias (`small-deb`), set `ssh-alias` and `ssh-host` so the runner gets a `Host` block for it.
- The runner builds the images, so it needs Docker, and `builder.location` must be `local` (scoped access refuses `server` and `remote`; there is no env override). Keep an operator Yoho file and a CI file (`config: yoho.ci.yml`) if the operator builds on the Server.
- `secrets.*` and `vars.*` in the caller are repository or organization level; a calling job cannot use an environment. The `environment` input gates the deploy job.
- LAN-only Server on a hosted runner: Cloudflare Tunnel (section 4) plus `install-cloudflared: true`, `ssh-alias` (no `ssh-host`), `ssh-known-hosts` (keyscan of the LAN address; the workflow rewrites the name to the alias and sets `HostKeyAlias`), and secrets `cloudflare-service-token-id` / `-secret`. They reach only the `yoho` steps.
- Otherwise a LAN-only Server needs a self-hosted runner on that network (`runs-on: '["self-hosted","macOS","ARM64"]'`).

GitLab: `glab variable set YOHO_GATE_KEY -R GROUP/PROJECT --masked --protected < ci-github`, then write the key to a file, add the host to `known_hosts`, install Yoho, and run `YOHO_ACCESS=scoped yoho deploy -d production`.

## 4. Server without a public IP (Cloudflare Tunnel)

Requires a managed tunnel (`proxy.tunnel.token_secret`); Quick Tunnels cannot carry SSH.

1. Cloudflare tunnel public hostname `ssh.example.com` → service **SSH**, URL `host.docker.internal:22`. Connectors from older Yoho versions need `yoho tunnel down && yoho tunnel up` to get the host entry.
2. Cloudflare Access self-hosted application for `ssh.example.com`: an allow policy for the team, and a **Service Auth** policy with a service token for CI.
3. Yoho file: `destinations.production.ssh: {via: cloudflare, hostname: ssh.example.com}`. Every machine running `yoho` needs `cloudflared`.
4. CI exports `TUNNEL_SERVICE_TOKEN_ID` and `TUNNEL_SERVICE_TOKEN_SECRET` from CI secrets.

## 5. When the Gate refuses

The error lists every reason. Common ones and the fix:

| Refusal | Fix |
|---|---|
| bind mount, `privileged`, `cap_add`, `devices`, host namespaces | Remove it; bake files into the image; use named volumes |
| `network_mode: bridge` / external network / `yoho` network | Leave `network_mode` out; Yoho attaches proxied Services to the Proxy |
| published host port | Operator adds it to `limits.ports`, or route through the Proxy |
| image cannot be pulled anonymously | Make it public, or operator adds the registry prefix to `limits.registries` |
| memory, CPU, replicas, pids above limits | Lower them, or ask the operator to raise `limits` |
| secret not stored for scoped deploys | Operator runs `yoho access secrets push` |
| rollback to a Release not deployed through the Gate | Ask the operator, or deploy that version again |
| locked by the operator or a backup | Wait; Members cannot clear operator locks |
| permission denied for a verb | Operator runs `yoho access add MEMBER --verbs …` |

## Not yet

Short-lived certificates, `yoho login` device codes, `yoho_token_` Access Tokens and GitHub OIDC (the Access Service) are planned, not shipped. Use restricted keys today.
