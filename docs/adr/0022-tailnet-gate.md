# Tailnet-only Gate with Tailscale identity

Status: Accepted. Amends ADR 0011 §3, §7 and §8 for Gates installed with `--network tailscale`.

## Context

ADR 0011 gives a Member a restricted SSH key (or, later, a short-lived certificate from the opt-in Access Service) for the `yoho-gate` user, reached through the Server's public sshd or a Cloudflare Tunnel. Teams that already run Tailscale have device posture, SSO and revocation there, and do not want sshd for `yoho-gate` on the internet or per-Member SSH keys to manage. Issue #105.

The WireGuard mesh (ADR 0018) is unrelated: it connects Servers to each other for Roles. It carries no operator or Member traffic and has no user identity.

## Decision

1. **A Gate network.** `yoho access install --network public|tailscale` (default: the Destination's `gate_network`, else `tailscale` when `tailscale status --json` on the Server reports `BackendState: Running`, else `public`). The choice is written to the root-owned `/etc/yoho/gate.json` as `network`. A missing field is `public`, so existing Gates are unchanged. `public` is ADR 0011 as it was.

2. **Reachability: Tailscale SSH only.** On a tailnet Gate:
   - The login shell of `yoho-gate` becomes the root-owned `/usr/local/lib/yoho/gate-shell` (POSIX sh). Tailscale SSH has no forced command, so the shell is one: it ignores its arguments (`-c COMMAND`, `-l`), sets a fixed `PATH` and runs `exec sudo -n /usr/local/bin/yoho gate --via tailscale`. The request protocol is unchanged (one JSON line on stdin); the sudoers rule is the same.
   - OpenSSH refuses `yoho-gate` through the drop-in `/etc/ssh/sshd_config.d/yoho-gate.conf` (`DenyUsers yoho-gate`). Install checks it with `sshd -t` and `sshd -T -C user=yoho-gate,…`, and fails (with a hint) if sshd does not read `sshd_config.d`. Reinstalling with `--network public` removes it.
   - The Gate refuses the other path too: `--via tailscale` on a public Gate, and a forced-command run (`--member`) on a tailnet Gate, are both denied. A rollout worker is started by the Gate itself and is exempt.
   - The operator adds an ssh rule to the tailnet policy with `"users": ["yoho-gate"]`; install prints it. The rule's `dst` must be a tag, so the Server is tagged (`tag:yoho-server`).
   - Rejected for now: OpenSSH bound to the tailnet address with `Match Address 100.64.0.0/10`. It keeps per-Member keys, which is what this ADR removes; it is in the backlog as a fallback for tailnets without Tailscale SSH.

3. **Identity (amends §3).** The Gate takes the peer address from `SSH_CONNECTION` (else `SSH_CLIENT`), which Tailscale SSH sets and the sudoers rule keeps. It must be in `100.64.0.0/10` or `fd7a:115c:a1e0::/48`; otherwise the Gate refuses without asking tailscaled. It then runs `tailscale whois --json ADDR` (exec, no shell, 5 second timeout) and reads the user login, node name, node ID and tags. A failed or timed-out whois refuses the request: the Gate fails closed. `members.yml` gains two selectors per Member, `tailscale: alice@example.com` and `tailscale_tag: tag:yoho-ci`. A tagged node is matched by its tags only (Tailscale gives it no user); an untagged node by its user's login, case-insensitively. Exactly one Member of the requested App Destination must match; none or several is refused. Verbs and grants are unchanged, and `yoho access add` refuses a selector another Member already has.

4. **Audit (amends §6).** On a tailnet Gate each `audit.log` line keeps its fields and adds `"via": "tailscale"` and `"tailscale": {"login", "node", "node_id", "tags"}` in place of a key fingerprint. Refused identities are audited too.

5. **Credentials (amends §7).** A tailnet Gate needs no Access Service and no Access Token: the tailnet is the identity provider. CI joins the tailnet with `tailscale/github-action` and an OAuth client that may only create ephemeral nodes tagged `tag:yoho-ci`.

6. **Servers without a public IP (amends §8).** A Server on a tailnet needs no Cloudflare Tunnel for the Gate. A Member Yoho file sets `gate_network: tailscale` and optionally `gate_address` (the Server's tailnet name); the CLI then connects to `yoho-gate@<gate_address or the Server's ssh host>` on port 22 and ignores `ssh: {via: cloudflare}` for the Gate.

7. **Doctor.** `yoho doctor` reads `gate.json` and, on a tailnet Gate, checks that tailscaled is logged in, that the Gate shell is `yoho-gate`'s shell, root-owned and this version's, and that OpenSSH refuses `yoho-gate`. It cannot read the tailnet policy and says so.

## Consequences

- Revocation is Tailscale's: removing a user or tag from the ssh rule, or the device from the tailnet, takes effect on the next connection. Removing the Member from `members.yml` works as before.
- `SSH_CONNECTION` is trusted as Tailscale SSH sets it. A tailnet policy whose ssh rule lets clients send `SSH_CONNECTION` or `SSH_CLIENT` (`acceptEnv`) would let a Member claim another tailnet address; the docs say never to allow those variables.
- Tailscale SSH can open local port forwards and SFTP for the logged-in user; the Gate shell cannot stop that. A Member can reach services bound to the Server's loopback and read files `yoho-gate` can read. The docs state this; keep databases and admin endpoints authenticated or off loopback, or keep the Gate public.
- Tailscale on the Server is an external dependency, like Docker, not a Go dependency. headscale works the same way (same CLI and LocalAPI).
- Tested with unit tests and a fake whois through `Serve`; a headscale-based CI job that deploys through a real tailnet Gate is in the backlog.
