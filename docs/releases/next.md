# Next

## Upgrade notes

- **Gate (`yoho access install`): `--network` is new; existing Gates are not switched.** `/etc/yoho/gate.json` without `network` means `public`, and rerunning `yoho access install` keeps the network recorded there unless you pass `--network` or set `gate_network`. A Gate installed before `gate.json` existed counts as public. Only a first install picks `tailscale` by itself, when the Server is logged in to a tailnet and Tailscale SSH is confirmed off. An explicit switch warns about Members left without a credential (no Tailscale selector, or no key).
- **Gate settings (`yoho access secrets push`): no.** `settings.json` and the secrets generation are unchanged. `members.yml` gains optional `tailscale` and `tailscale_tag` fields per Member; an older Gate ignores them (it has no tailnet mode).
- **Older Gate and new compose:** unchanged; the Gate protocol and verb arguments are the same.
- **`yoho access add` for an existing Member keeps its verbs unless `--verbs` is given** (before, rerunning without `--verbs` reset them to `all`).
- **Running containers: no restarts.** **Proxy: unchanged.**
- **New on-Server files (tailnet Gate only):** `/etc/yoho/gate-keys` (sshd's AuthorizedKeysCommand) and `/etc/ssh/sshd_config.d/yoho-gate.conf` (Match blocks: the Gate for tailnet peers, `DenyUsers yoho-gate` elsewhere); sshd is reloaded. Needs OpenSSH 8.2+ reading `sshd_config.d`, sshd on port 22 of the tailnet, and Tailscale SSH confirmed off. `yoho access install --network public` removes the drop-in.

## Changes

- **Tailnet-only Gate** (#105, ADR 0022): `yoho access install --network tailscale` makes OpenSSH serve `yoho-gate` only to tailnet peers, with forwarding off, and each Member's Tailscale login (`yoho access add alice --tailscale alice@example.com`) or tag (`--tailscale-tag tag:yoho-ci`) as the credential: no public sshd for `yoho-gate`, no stored Member keys (any key completes the handshake; the CLI makes one if needed). New Destination keys `gate_network: public|tailscale` and `gate_address`. `yoho access ls` (alias `yoho access members`) shows a TAILSCALE column; `audit.log` lines on a tailnet Gate add `via` and `tailscale` (login, node, node ID, tags). `yoho doctor` checks the Gate (tailscaled, Tailscale SSH not taking the port, the keys command, sshd's effective config for tailnet and public peers, the listen address and AllowUsers/AllowGroups). `yoho access install` takes a Server-wide lock, `/etc/yoho/gate.lock.d` (if an install was killed, remove it), and a first install writes `/etc/yoho/gate.pending` until `gate.json` exists. A public Gate on a Server with Tailscale SSH on gets a warning: the Tailscale SSH policy must not allow `yoho-gate`. See `docs/site/access-tailscale.md`.
