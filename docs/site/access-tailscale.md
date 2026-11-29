# Team access over Tailscale

If your team already uses [Tailscale](https://tailscale.com) (or [headscale](https://headscale.net)), the Gate can be reachable only inside the tailnet, and a Member's tailnet identity becomes the credential. There is no public SSH for `yoho-gate`, no per-Member key to manage and no Access Token. Everything else in [Sharing one App with a team](team-access.md) still applies: the same verbs, the same deploy policy, the same `members.yml` grants. See [ADR 0022](https://github.com/yoho-build/yoho/blob/main/docs/adr/0022-tailnet-gate.md) for the design.

## How it works

- OpenSSH serves `yoho-gate` only when a tailnet peer connects to one of the Server's tailnet addresses. Then a `Match` block in `/etc/ssh/sshd_config.d/yoho-gate.conf` forces the Gate (`sudo -n /usr/local/bin/yoho gate --via tailscale`). It turns off TTYs, TCP, socket, X11 and agent forwarding, tunnels and user rc files. From any other address, sshd denies `yoho-gate`. Operator SSH is not affected.
- sshd accepts any SSH key the Member offers, through a root-owned `AuthorizedKeysCommand` (`/etc/yoho/gate-keys`) that echoes the key back restricted to the Gate. No key is stored or shared; the key only completes the SSH handshake.
- The Gate reads `SSH_CONNECTION` and checks that the client is a tailnet address (`100.64.0.0/10` or `fd7a:115c:a1e0::/48`), the connection arrived on the Server's own tailnet address (`tailscale status`), the client is not the Server itself, and Tailscale SSH is off (`tailscale debug prefs`). Then it asks tailscaled who the client is (`tailscale whois`). It refuses when tailscaled cannot answer.
- The identity selects one Member: a person by their tailnet login (`--tailscale alice@example.com`), a tagged node such as a CI runner by its tag (`--tailscale-tag tag:yoho-ci`). No match, or more than one, is refused.
- `audit.log` records the Tailscale login, node name, node ID and tags of every request.

## Operator: set up once

1. Put the Server on the tailnet with a tag, **without** Tailscale SSH. Tailscale SSH (`--ssh`) would take port 22 on the tailnet address, so OpenSSH would never see Members:

   ```sh
   # on the Server
   tailscale up --advertise-tags=tag:yoho-server
   tailscale set --ssh=false      # if Tailscale SSH was on
   ```

   Tailscale SSH must stay off on a Server with a tailnet Gate: it would answer port 22 for `yoho-gate` with a shell instead of the Gate. `yoho access install`, `yoho doctor` and the Gate itself check `tailscale debug prefs` and refuse while it is on or cannot be read.

2. Let Members reach the Server's SSH port in the tailnet policy file. This is a plain network grant, not an `ssh` rule:

   ```json
   "tagOwners": {
     "tag:yoho-server": ["autogroup:admin"],
     "tag:yoho-ci":     ["autogroup:admin"]
   },
   "grants": [
     {"src": ["alice@example.com", "bob@example.com", "tag:yoho-ci"], "dst": ["tag:yoho-server"], "ip": ["tcp:22"]}
   ]
   ```

   With the older `acls` syntax: `{"action": "accept", "src": [...], "dst": ["tag:yoho-server:22"]}`.

3. Install the Gate:

   ```sh
   yoho access install --network tailscale -d production
   yoho access secrets push -d production
   yoho access add alice --verbs all --tailscale alice@example.com -d production
   yoho access add ci --verbs deploy,releases,rollback --tailscale-tag tag:yoho-ci -d production
   yoho access ls -d production       # MEMBER  VERBS  TAILSCALE  KEYS
   yoho doctor -d production          # tailscaled, Tailscale SSH, the keys command, sshd
   ```

   `access install --network tailscale` needs OpenSSH 8.2 or newer, with `Include /etc/ssh/sshd_config.d/*.conf` at the top of `/etc/ssh/sshd_config` (the default on current Debian and Ubuntu), and sshd listening on port 22 on all addresses or the tailnet address. It does four things:
   - installs the keys command and checks it and every directory above it are root-owned and not group or other writable (sshd ignores it otherwise);
   - writes the drop-in and checks it with `sshd -t` and `sshd -T` for a tailnet peer, a public peer, a non-tailnet local address and another user;
   - reloads sshd (on every run); if the reload fails it restores the previous drop-in and stops;
   - writes `"network": "tailscale"` to `/etc/yoho/gate.json`, only after all of the above succeeded.

   If the effective configuration is not exactly right, the install stops and restores the previous drop-in. For example, a global `DenyUsers yoho-gate`, or an `AcceptEnv` that lets clients set `SSH_CONNECTION`.

   **Defaults.** On a first install (no `/etc/yoho/gate.json`), `tailscale` is the default when the Server is logged in to a tailnet and Tailscale SSH is off. After that, `access install` keeps the recorded network until you pass `--network` or set `gate_network` on the Destination; a Gate installed before `gate.json` existed counts as public. Switching warns about Members left without a credential: Members without a Tailscale selector when you switch to `tailscale`, Members without a key when you switch back to `public`. `--network public` removes the drop-in (only if `sshd -t` and the reload succeed), and restricted keys work again.

Login names are what Tailscale shows in the admin console or `tailscale whois` (`alice@example.com`, `octocat@github`, or a bare headscale user name). Rerunning `access add` for an existing Member to add a selector keeps its verbs unless you also pass `--verbs`; a selector is kept when you run it without one; pass `--tailscale ''` to clear it.

## Member: connect over the tailnet

The shared Yoho file marks the Destination scoped and tailnet:

```yaml
destinations:
  production:
    servers: [main]
    access: scoped
    gate_network: tailscale
    gate_address: web-1.tail1234.ts.net   # the Server's tailnet name (default: servers.main.ssh)
```

Be on the tailnet (`tailscale status`) and use the usual commands. The CLI runs `ssh yoho-gate@web-1.tail1234.ts.net`. Any SSH key works, and no one has to add it. The CLI always offers only its own passphrase-less key, `~/.config/yoho/tailnet-gate_ed25519` (on macOS, `~/Library/Application Support/yoho/`), made on first use and passed with `-i` and `-o IdentitiesOnly=yes`, so a default key with a passphrase or an agent with many keys never gets in the way:

```sh
yoho deploy -d production
yoho app logs web -f -d production
```

From outside the tailnet, or to the Server's public address, sshd refuses `yoho-gate`. Removing you from the grant, or your device from the tailnet, revokes access on the next connection.

## Deploy from GitHub Actions

CI joins the tailnet as an ephemeral node tagged `tag:yoho-ci` and deploys through the Gate. No SSH key or Access Token is stored, only a Tailscale OAuth client. The runner's throwaway SSH key is made on the fly.

1. In the Tailscale admin console, create an OAuth client with the `auth_keys` write scope limited to `tag:yoho-ci`. Store its ID and secret as `TS_OAUTH_CLIENT_ID` and `TS_OAUTH_SECRET` in the repository's secrets.
2. Add the Member: `yoho access add ci --verbs deploy,releases,rollback --tailscale-tag tag:yoho-ci -d production`.
3. Store the Server's verified host key line for the Gate host as the repository variable `YOHO_GATE_KNOWN_HOSTS` (Yoho's ssh runs in batch mode, so an unknown host key fails the connection). Get it with `ssh-keyscan -t ed25519 web-1.tail1234.ts.net` from a tailnet device and compare its fingerprint with `ssh-keygen -lf /etc/ssh/ssh_host_ed25519_key.pub` on the Server.
4. Use a workflow like this one:

```yaml
# .github/workflows/deploy.yml
name: deploy
on:
  push:
    tags: ["v*"]
jobs:
  deploy:
    runs-on: ubuntu-latest
    steps:
      - uses: actions/checkout@v4
      - uses: tailscale/github-action@v3
        with:
          oauth-client-id: ${{ secrets.TS_OAUTH_CLIENT_ID }}
          oauth-secret: ${{ secrets.TS_OAUTH_SECRET }}
          tags: tag:yoho-ci
      - name: Trust the Server's SSH host key
        # The line from `ssh-keyscan -t ed25519 web-1.tail1234.ts.net`, checked
        # once against `ssh-keygen -lf /etc/ssh/ssh_host_ed25519_key.pub` on
        # the Server, stored as a repository variable.
        run: |
          install -d -m 0700 ~/.ssh
          printf '%s\n' "${{ vars.YOHO_GATE_KNOWN_HOSTS }}" >> ~/.ssh/known_hosts
      - name: Install yoho
        run: curl -fsSL https://yohobuild.com/install.sh | sh
      - name: Deploy through the Gate
        env:
          YOHO_ACCESS: scoped
        run: |
          yoho releases -d production
          yoho deploy -d production
```

The runner's node is ephemeral and disappears when the job ends. The audit log shows the tag and the runner's node name for every request.

## What to know

- **tailscaled down.** The Gate refuses everyone while it cannot ask tailscaled. Operator SSH is unaffected. `yoho doctor` reports it.
- **Tailscale SSH.** Keep it off (`tailscale set --ssh=false`). While it is on, or its state cannot be read, the Gate refuses every Member and `yoho doctor` reports an error.
- **sshd settings.** Install fails, with a hint, unless sshd listens on port 22 on one of the Server's own tailnet addresses (from `tailscale status`) or the wildcard of that address's family (`0.0.0.0` covers IPv4 only, `::` IPv6 only), and unless `AllowUsers`/`AllowGroups` admit `yoho-gate` (by name or one of its groups) and `DenyUsers`/`DenyGroups` do not deny it, as `sshd -T` evaluates them for a tailnet peer. An entry scoped to an address (`AllowUsers yoho-gate@100.64.0.0/10`) is reported as unverified, a warning: Yoho cannot check it against every Member's address. `yoho doctor` reports the same.
- **Interrupted switch.** If `yoho access install --network public` stops after removing the drop-in but before sshd reloaded, the next run finishes the reload (or puts the drop-in back if the reload fails again). A network switch always reloads sshd, and `gate.json` is written only after the reload succeeded.
- **A public Gate on a Server with Tailscale SSH.** You may keep Tailscale SSH on a Server whose Gate is `public`, but then your Tailscale SSH policy must not allow the user `yoho-gate`: `autogroup:nonroot` includes it, and a Tailscale SSH session as `yoho-gate` is a shell, not the Gate. `yoho access install` and `yoho doctor` warn while Tailscale SSH is on or unknown. The Gate (on Linux) also refuses a request whose process ancestry includes `tailscaled`, but that check is best-effort and can be bypassed (a process reparented to init hides its ancestry; unreadable `/proc` allows the request). The only fix is a Tailscale SSH policy that excludes `yoho-gate`, or Tailscale SSH off.
- **headscale.** Works the same way: it uses the same `tailscale` CLI and LocalAPI on the Server.
- **WireGuard mesh.** The [mesh](mesh.md) connects Servers for Roles. It carries no Member traffic and is unrelated to a tailnet Gate.
