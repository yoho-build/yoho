# Never recreate a running shared Proxy during deploy without --force

## Context

`yoho-proxy` is a single Server-wide `kamal-proxy` container shared by every proxied App on that Server (ADR 0004). Recreating it interrupts traffic to **all** Apps on the Server for roughly a second and drops established connections.

Previously, `proxy.BootWith` treated any mismatch in the `yoho.proxy.config` fingerprint (which includes the pinned `kamal-proxy` image tag as well as ports, bind address and `proxy.metrics`) as a trigger to stop and recreate `yoho-proxy` during `yoho deploy`, `yoho apply` and `yoho rollback`. When multiple Apps share a Server and run different Yoho releases (whose pinned `DefaultImage` differs) or different `proxy.*` settings, alternating deploys silently upgraded and **downgraded** `yoho-proxy` back and forth, causing brief downtime for every App on every deploy and bypassing `yoho proxy upgrade`'s downgrade refusal and route verification.

## Decision

Decouple App deploys from recreating the shared Proxy:

1. **`deploy`, `apply` and `rollback` never recreate an existing `yoho-proxy` by default.**
   - If `yoho-proxy` is missing, create it (and under the Server-wide lock, if another deploy created or recovered it first, keep it rather than replacing it).
   - If `yoho-proxy` exists and is stopped, start it without recreating it.
   - If `yoho-proxy` exists and its image or configuration differs from the App's configuration, keep the running container as-is and emit a drift notice pointing to `yoho proxy upgrade`, `yoho proxy boot`, or `--force`.
   - `yoho plan` reports such drift as a no-op with a warning (not a planned change), so `plan --detailed-exitcode` and `apply` do not trigger spurious deploys.
2. **Recreating during `deploy`, `apply`, `plan` or `rollback` requires `--force`** (operator access only; Members through the Gate can never force-recreate the shared Proxy).
   - With `--force`, `yoho plan` reports `proxy yoho-proxy` as a `replace` with `downtime: true`, and `deploy`/`apply`/`rollback` recreate it (allowing both upgrades and downgrades).
   - Saved approval plans record `force_proxy` so `yoho plan --force --out` and `yoho apply --plan` stay consistent; `apply --plan` is mutually exclusive with `--force`.
3. **Explicit Proxy commands remain the primary way to change `yoho-proxy`:**
   - `yoho proxy upgrade` recreates with route verification and refuses downgrades unless `--allow-downgrade`.
   - `yoho proxy boot` starts or reconfigures the Proxy and refuses downgrading a newer running image unless `--force` is passed (checked before pulling or running `pre-proxy-reboot`).

## Consequences

- Apps on the same Server running different Yoho versions or `proxy.*` settings stop flapping `yoho-proxy`.
- Existing CI jobs pinned to older Yoho releases (before this change) still run the old `BootWith` behavior until upgraded once.
- Supersedes the "Upgrading kamal-proxy" deploy auto-recreate behavior noted in [ADR 0004](0004-kamal-proxy-for-zero-downtime.md).
