# Team access over Tailscale

If your team already uses [Tailscale](https://tailscale.com) (or [headscale](https://headscale.net)), the Gate can be reachable only inside the tailnet, and a Member's tailnet identity becomes the credential. There is no public SSH for `yoho-gate`, no per-Member SSH key and no Access Token. Everything else in [Sharing one App with a team](team-access.md) still applies: the same verbs, the same deploy policy, the same `members.yml` grants. See [ADR 0022](https://github.com/yoho-build/yoho/blob/main/docs/adr/0022-tailnet-gate.md) for the design.

## How it works

- Members log in as `yoho-gate` over **Tailscale SSH**. Its login shell is `/usr/local/lib/yoho/gate-shell`, a root-owned script that ignores whatever command the client sends and runs only `sudo -n /usr/local/bin/yoho gate --via tailscale`.
- The Gate reads the client address from `SSH_CONNECTION`, checks it is a tailnet address (`100.64.0.0/10` or `fd7a:115c:a1e0::/48`), and asks tailscaled who it is (`tailscale whois`). It refuses when tailscaled cannot answer.
- The identity selects one Member: a person by their tailnet login (`--tailscale alice@example.com`), a tagged node such as a CI runner by its tag (`--tailscale-tag tag:yoho-ci`). No match, or more than one, is refused.
- OpenSSH refuses `yoho-gate` (`DenyUsers yoho-gate` in `/etc/ssh/sshd_config.d/yoho-gate.conf`), so the tailnet is the only way in. Operator SSH is not affected.
- `audit.log` records the Tailscale login, node name, node ID and tags of every request.

## Operator: set up once

1. Put the Server on the tailnet with Tailscale SSH enabled and a tag:

   ```sh
   # on the Server
   tailscale up --ssh --advertise-tags=tag:yoho-server
   ```

2. Add an ssh rule to the tailnet policy file. `dst` must be a tag; `users` must be the Gate user; `src` lists the people and CI tags that may use the Gate:

   ```json
   "tagOwners": {
     "tag:yoho-server": ["autogroup:admin"],
     "tag:yoho-ci":     ["autogroup:admin"]
   },
   "ssh": [
     {"action": "accept", "src": ["alice@example.com", "bob@example.com", "tag:yoho-ci"], "dst": ["tag:yoho-server"], "users": ["yoho-gate"]}
   ]
   ```

   Members also need network access to the Server's port 22 in `acls` (or `grants`). Never list `SSH_CONNECTION` or `SSH_CLIENT` in an ssh rule's `acceptEnv`: the Gate trusts those variables to name the client.

3. Install the Gate. When `tailscale status` on the Server shows a logged-in node, `tailscale` is the default; `--network tailscale` makes it explicit and fails if the Server is not on a tailnet:

   ```sh
   yoho access install --network tailscale -d production
   yoho access secrets push -d production
   yoho access add alice --verbs all --tailscale alice@example.com -d production
   yoho access add ci --verbs deploy,releases,rollback --tailscale-tag tag:yoho-ci -d production
   yoho access ls -d production       # MEMBER  VERBS  TAILSCALE  KEYS
   yoho doctor -d production          # checks tailscaled, the Gate shell and OpenSSH
   ```

   `access install --network tailscale` installs the Gate shell, makes it the login shell of `yoho-gate`, writes the sshd drop-in (checked with `sshd -t` and `sshd -T`) and reloads sshd, and writes `"network": "tailscale"` to `/etc/yoho/gate.json`. It prints the ssh rule above with the Server's tag. If sshd does not read `/etc/ssh/sshd_config.d/` the install stops: add `Include /etc/ssh/sshd_config.d/*.conf` at the top of `/etc/ssh/sshd_config` and run it again.

   You can also set `gate_network: tailscale` on the Destination; it is then the default for `access install`. To go back, run `yoho access install --network public`: it restores `/bin/sh`, removes the drop-in, and restricted keys work again.

Login names are what Tailscale shows in the admin console or `tailscale whois` (`alice@example.com`, `octocat@github`). A selector is kept when you run `access add` again without it; pass `--tailscale ''` to clear it.

## Member: connect over the tailnet

The shared Yoho file marks the Destination scoped and tailnet:

```yaml
destinations:
  production:
    servers: [main]
    access: scoped
    gate_network: tailscale
    gate_address: web-1.tail1234.ts.net   # default: the host of servers.main.ssh
```

Be on the tailnet (`tailscale status`) and use the usual commands. The CLI runs `ssh yoho-gate@web-1.tail1234.ts.net` (port 22; Tailscale SSH does not use the Server's ssh port), with no key:

```sh
yoho deploy -d production
yoho app logs web -f -d production
```

From the public internet, or with a key through OpenSSH, the Gate is refused. Removing you from the ssh rule, or your device from the tailnet, revokes access on the next connection.

## Deploy from GitHub Actions

CI joins the tailnet as an ephemeral node tagged `tag:yoho-ci` and deploys through the Gate. No SSH key or Access Token is stored, only a Tailscale OAuth client.

1. In the Tailscale admin console, create an OAuth client with the `auth_keys` write scope limited to `tag:yoho-ci`. Store its ID and secret as `TS_OAUTH_CLIENT_ID` and `TS_OAUTH_SECRET` in the repository's secrets.
2. Add the Member: `yoho access add ci --verbs deploy,releases,rollback --tailscale-tag tag:yoho-ci -d production`.
3. Use a workflow like this one:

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

- **Port forwarding and SFTP.** Tailscale SSH lets a logged-in user open local port forwards and SFTP sessions; the Gate shell cannot turn those off. A Member can therefore reach services bound to the Server's loopback (`127.0.0.1`) and read files the `yoho-gate` user can read. Keep databases and admin endpoints authenticated, or use the public Gate, whose keys are `restrict`ed.
- **Port 22 on the tailnet address.** With `tailscale up --ssh`, tailscaled answers port 22 on the Server's tailnet address for every user. If the operator reaches the Server by its tailnet address too, the ssh rule must also allow the operator's deploy user; operator SSH by the public address or another port still goes to OpenSSH.
- **tailscaled down.** The Gate refuses everyone while it cannot ask tailscaled. Operator SSH is unaffected. `yoho doctor` reports it.
- **headscale.** Works the same way: it uses the same `tailscale` CLI and LocalAPI on the Server.
- **WireGuard mesh.** The [mesh](mesh.md) connects Servers for Roles. It carries no Member traffic and is unrelated to a tailnet Gate.
