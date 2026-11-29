# Tailnet-only Gate with Tailscale identity

Status: Accepted. Amends ADR 0011 §3, §7 and §8 for Gates installed with `--network tailscale`.

## Context

ADR 0011 gives a Member a restricted SSH key (or, later, a short-lived certificate from the opt-in Access Service) for the `yoho-gate` user, reached through the Server's public sshd or a Cloudflare Tunnel. Teams that already run Tailscale have device posture, SSO and revocation there, and do not want sshd for `yoho-gate` on the internet or per-Member SSH keys to manage. Issue #105.

The WireGuard mesh (ADR 0018) is unrelated: it connects Servers to each other for Roles. It carries no operator or Member traffic and has no user identity.

## Decision

1. **A Gate network.** `yoho access install --network public|tailscale`. Default: the Destination's `gate_network`; else the `network` recorded in an existing `/etc/yoho/gate.json`; on a first install only (no `gate.json`), `tailscale` when `tailscale status --json` on the Server reports `BackendState: Running` and Tailscale SSH does not take port 22, else `public`. The choice is written to the root-owned `gate.json`. A missing field is `public`, so existing Gates are unchanged, and rerunning install never switches an existing Gate by itself. An explicit switch warns about Members left without a usable credential: Members without a Tailscale selector when switching to `tailscale`, Members without a key when switching to `public`. `public` is ADR 0011 as it was.

2. **Reachability: OpenSSH, only from the tailnet.** The boundary is OpenSSH, which can turn every side channel off. Tailscale SSH was rejected as the boundary: it cannot block local port forwarding or SFTP for the logged-in user. The drop-in `/etc/ssh/sshd_config.d/yoho-gate.conf` holds:
   - `Match User yoho-gate Address 100.64.0.0/10,fd7a:115c:a1e0::/48 LocalAddress 100.64.0.0/10,fd7a:115c:a1e0::/48` with `ForceCommand sudo -n /usr/local/bin/yoho gate --via tailscale` (the existing sudo path and sudoers rule), `PermitTTY no`, `DisableForwarding yes`, and each of `AllowTcpForwarding no`, `AllowStreamLocalForwarding no`, `X11Forwarding no`, `AllowAgentForwarding no`, `PermitTunnel no` and `PermitUserRC no` set explicitly: before OpenSSH 10, `DisableForwarding` alone missed X11 and agent forwarding (CVE-2025-32728).
   - Authentication in that Match: `AuthenticationMethods publickey`, `AuthorizedKeysFile none`, and `AuthorizedKeysCommand /usr/local/lib/yoho/gate-keys %u %t %k` run as `nobody`. The root-owned script echoes the offered key back, for the Gate user only, as `restrict,command="…" TYPE KEY`. Any key the Member's client offers is accepted. Nothing is shared and no key is stored. The tailnet identity checked by the Gate is the only credential. Members still need some SSH key: the CLI uses the agent or a default key, and makes `~/.config/yoho/tailnet-gate_ed25519` when there is none.
   - Two more blocks, `Match User yoho-gate Address *,!100.64.0.0/10,!fd7a:115c:a1e0::/48` and the same with `LocalAddress`, each with `DenyUsers yoho-gate`. A list of only negations never matches in sshd, hence the leading `*`. There is no global `DenyUsers`, which would beat the tailnet Match.
   - Install requires OpenSSH 7.4 or newer, and in practice 8.2 or newer, because `sshd_config.d` needs `Include`. It runs `sshd -t`, then `sshd -T -C` for four cases: a tailnet peer on a tailnet address, a public peer, a tailnet peer on a non-tailnet local address, and another user from the tailnet. It fails, restoring the previous drop-in, unless the effective configuration is exactly as above: the Gate user denied in both outside cases, no Match leaking to other users, and no `AcceptEnv` pattern that would let a client set `SSH_CONNECTION` or `SSH_CLIENT`. `AcceptEnv` accumulates in sshd and cannot be emptied inside a Match, so it is checked instead. Then it reloads sshd. Reinstalling with `--network public` removes the drop-in.
   - **Port 22 hijack.** With Tailscale SSH on (`tailscale up --ssh`, `RunSSH` in `tailscale debug prefs`), tailscaled answers tailnet port 22 and OpenSSH never sees the connection. Install refuses `tailscale` then, with a hint: `tailscale set --ssh=false`, or have sshd also listen on another port and pass `--gate-port PORT`, recorded in `gate.json`, with Members setting `gate_address HOST:PORT`. Auto-detection picks `public`.
   - The tailnet policy needs a plain grant from the Members to `tcp:22` (or the Gate port) on the Server's tag. It does not need an `ssh` rule. Install prints the snippet.
   - The Gate also refuses the other path: `--via tailscale` on a public Gate, and a key's forced command (`--member`) on a tailnet Gate. A rollout worker is started by the Gate itself and is exempt.

3. **Identity (amends §3).** The Gate reads `SSH_CONNECTION`, which sshd sets. It refuses unless the peer is in `100.64.0.0/10` or `fd7a:115c:a1e0::/48` and the local address (third field) is one of the Server's own tailnet addresses (`tailscale ip`). Only then does it run `tailscale whois --json PEER` (exec, no shell, 5 second timeout for both calls). It reads the user login, node name, node ID and tags. Any failure refuses the request: the Gate fails closed. `members.yml` gains two selectors per Member, `tailscale: alice@example.com` and `tailscale_tag: tag:yoho-ci`. A tagged node is matched by its tags only, since Tailscale gives it no user. An untagged node is matched by its user's login, case-insensitively. Exactly one Member of the requested App Destination must match; none or several is refused. Verbs and grants are unchanged, and `yoho access add` refuses a selector another Member already has.

4. **Audit (amends §6).** On a tailnet Gate each `audit.log` line keeps its fields and adds `"via": "tailscale"` and `"tailscale": {"login", "node", "node_id", "tags"}` in place of a key fingerprint. Refused identities are audited too.

5. **Credentials (amends §7).** A tailnet Gate needs no Access Service and no Access Token: the tailnet is the identity provider. CI joins the tailnet with `tailscale/github-action` and an OAuth client that may only create ephemeral nodes tagged `tag:yoho-ci`.

6. **Servers without a public IP (amends §8).** A Server on a tailnet needs no Cloudflare Tunnel for the Gate. A Member Yoho file sets `gate_network: tailscale` and `gate_address` (the Server's tailnet name). The CLI connects to `yoho-gate@gate_address` and ignores `ssh: {via: cloudflare}` for the Gate.

7. **Doctor.** `yoho doctor` reads `gate.json` and, on a tailnet Gate, checks:
   - tailscaled is logged in;
   - Tailscale SSH is not intercepting the Gate port;
   - the AuthorizedKeysCommand and its directory are root-owned and not writable, and it is this version's;
   - sshd's effective configuration for both address classes, with root, by the same check as install.

   It cannot read the tailnet policy and says so.

## Consequences

- Revocation is Tailscale's: removing a user or tag from the grant, or the device from the tailnet, takes effect on the next connection. Removing the Member from `members.yml` works as before.
- Members get exactly what a restricted key gets on a public Gate: no TTY, no forwarding of any kind, no user rc, no environment beyond the server's `AcceptEnv`, which install checks.
- Tailscale on the Server is an external dependency, like Docker, not a Go dependency. headscale works the same way, with the same CLI and LocalAPI.
- Tested with unit tests: a fake whois and fake local addresses through `Serve`, the AuthorizedKeysCommand run in a temporary directory, and the drop-in checked by the real `sshd -T` where the test machine has one. A headscale-based CI job that deploys through a real tailnet Gate is in the backlog.
