# Next

## Upgrade notes

- **Gate (`yoho access install`): `--network` is new, and its default depends on the Server.** Existing Gates stay public: `/etc/yoho/gate.json` without `network` means `public`, and a public Gate behaves exactly as before. But `yoho access install` without `--network` now picks `tailscale` when `tailscale status` on the Server shows a logged-in node. To keep a public Gate on such a Server, pass `--network public` or set `gate_network: public` on the Destination before you rerun install.
- **Gate settings (`yoho access secrets push`): no.** `settings.json` and the secrets generation are unchanged. `members.yml` gains optional `tailscale` and `tailscale_tag` fields per Member; an older Gate ignores them (it has no tailnet mode).
- **Older Gate and new compose:** unchanged; the Gate protocol and verb arguments are the same.
- **Running containers: no restarts.** **Proxy: unchanged.**
- **New on-Server files (tailnet Gate only):** `/usr/local/lib/yoho/gate-shell` (the Gate user's login shell) and `/etc/ssh/sshd_config.d/yoho-gate.conf` (`DenyUsers yoho-gate`). `yoho access install --network public` removes the drop-in and restores `/bin/sh`.

## Changes

- **Tailnet-only Gate** (#105, ADR 0022): `yoho access install --network tailscale` makes the Gate reachable only over Tailscale SSH, with each Member's Tailscale login (`yoho access add alice --tailscale alice@example.com`) or tag (`--tailscale-tag tag:yoho-ci`) as the credential: no public sshd for `yoho-gate`, no per-Member SSH keys. New Destination keys `gate_network: public|tailscale` and `gate_address`. `yoho access ls` (alias `yoho access members`) shows a TAILSCALE column; `audit.log` lines on a tailnet Gate add `via` and `tailscale` (login, node, node ID, tags). `yoho doctor` checks the Gate (tailscaled, the Gate shell, OpenSSH refusing `yoho-gate`). See `docs/site/access-tailscale.md`.
