// Package config defines the Yoho file (yoho.yml / .toml / .json / .jsonc)
// and the per-Service `x-yoho` compose extension.
//
// All formats are decoded to a generic map first and then into these structs
// through encoding/json, so the json tags are the single source of truth for
// field names in every format and in the generated JSON Schema.
package config

// Config is the Yoho file: where and how an App is deployed.
type Config struct {
	Schema string `json:"$schema,omitempty" jsonschema:"description=Optional JSON Schema URL for editors"`

	// App name. Lowercase letters, digits and dashes. Used in compose project
	// names (yoho-<app>-<destination>) and Server paths.
	App string `json:"app" jsonschema:"required,pattern=^[a-z0-9][a-z0-9-]*$"`

	// Compose files relative to the Yoho file. Default: compose.yaml, then
	// compose.yml, docker-compose.yaml, docker-compose.yml.
	Compose []string `json:"compose,omitempty"`

	// Servers by name.
	Servers map[string]Server `json:"servers" jsonschema:"required"`

	// Destinations by name, e.g. production, staging.
	Destinations map[string]Destination `json:"destinations" jsonschema:"required"`

	Network NetworkConfig `json:"network,omitempty"`

	Previews *PreviewsConfig `json:"previews,omitempty"`

	Builder   Builder       `json:"builder,omitempty"`
	Transport Transport     `json:"transport,omitempty"`
	Registry  *Registry     `json:"registry,omitempty"`
	Secrets   SecretsConfig `json:"secrets,omitempty"`
	Proxy     ProxyConfig   `json:"proxy,omitempty"`
	Backups   BackupsConfig `json:"backups,omitempty"`
	Setup     SetupConfig   `json:"setup,omitempty"`
	Hooks     HooksConfig   `json:"hooks,omitempty"`

	// Number of Releases kept per Server for rollback. Default 5.
	RetainReleases int `json:"retain_releases,omitempty" jsonschema:"minimum=1"`

	// Maximum lifetime of an automatic Destination lock before a dead run's
	// lock expires (Go duration such as 10m or 20m; 0 disables automatic
	// expiry). Default 10m; range 30s..24h or 0. Manual locks, Backups,
	// Scheduled Jobs, Swarm, cutovers, and Gate locks are exempt.
	LockTTL string `json:"lock_ttl,omitempty" jsonschema:"description=Automatic Destination lock TTL (Go duration 30s..24h such as 10m, or 0 to disable). Default 10m"`
}

// Server is a machine reachable over SSH.
type Server struct {
	// SSH target: [user@]host[:port]. Honors ~/.ssh/config, agent, ProxyJump.
	SSH string `json:"ssh" jsonschema:"required"`
	// Use sudo -n for privileged steps (setup, schedule install).
	Sudo bool `json:"sudo,omitempty"`
	// Absolute base directory for Yoho state on this Server. Default
	// /var/lib/yoho. Use a home directory path when sudo is unavailable.
	Root string `json:"root,omitempty"`
	// Private address reachable from other Servers (Tailscale, VPC), used by Roles.
	PrivateAddress string `json:"private_address,omitempty"`
	// Public WireGuard host[:port], or none for outbound-only hub access.
	Endpoint string `json:"endpoint,omitempty"`
	// Arbitrary labels, reserved for Roles / Swarm placement.
	Labels map[string]string `json:"labels,omitempty"`
	// Tags select per-Server environment from x-yoho.tags. Later tags win;
	// the Server's own name is an implicit tag that wins over all of them.
	Tags []string `json:"tags,omitempty" jsonschema:"uniqueItems=true,pattern=^[a-z0-9][a-z0-9-]*$"`
}

// Destination is a named environment of an App.
type Role struct {
	Services []string `json:"services" jsonschema:"required,minItems=1"`
	Servers  []string `json:"servers" jsonschema:"required,minItems=1"`
}

// Connection exposes a singleton Service to its declared consumers.
type Connection struct {
	Service   string   `json:"service" jsonschema:"required"`
	Port      int      `json:"port" jsonschema:"required,minimum=1,maximum=65535"`
	Consumers []string `json:"consumers" jsonschema:"required,minItems=1"`
	// Instances names each provider Server's copy <server>.m.<service> (and
	// <server>.m.<service>.<app>.yoho.internal), so the provider may run on
	// several Servers. Non-proxied providers with one container per Server
	// only; a provider cannot consume its own instance Connection.
	Instances bool `json:"instances,omitempty"`
}

type Destination struct {
	Roles       map[string]Role       `json:"roles,omitempty"`
	Connections map[string]Connection `json:"connections,omitempty"`
	// Servers running this Destination. Compose without Roles requires one;
	// Swarm uses the first as manager.
	Servers []string `json:"servers" jsonschema:"required,minItems=1"`
	// Runtime: compose (default) or swarm. Switching requires downtime.
	Runtime string `json:"runtime,omitempty" jsonschema:"enum=compose,enum=swarm"`
	// Extra non-secret environment for compose interpolation (image tags, ports).
	Env map[string]string `json:"env,omitempty"`
	// Overrides for this Destination's Proxy.
	Proxy *ProxyConfig `json:"proxy,omitempty"`
	// Absolute directory on the Server holding this Destination's App
	// directory (releases, secrets, generated secrets, hmac.key), for example
	// /home/deb/apps/elpoca-engine. Default: <root>/apps/<app>/<destination>.
	// When set, that canonical path becomes a symlink to app_dir; compose
	// project, volume, route and job names do not change. app_dir must be
	// outside root, not exist yet or be empty, and Yoho owns it completely.
	// Changing it moves the directory (same filesystem only) on the next
	// deploy or apply.
	AppDir string `json:"app_dir,omitempty"`
	// Access: operator (default) runs every command over full SSH. scoped
	// reaches this one App through the Gate on the Server (`yoho access`):
	// deploy, plan, rollback, releases, app ps/logs/stats, tui and ui only, no
	// shell, no Docker, no secret values. YOHO_ACCESS overrides it.
	Access string `json:"access,omitempty" jsonschema:"enum=operator,enum=scoped"`
	// Unix user of the Gate on the Server for access: scoped. Default yoho-gate.
	GateUser string `json:"gate_user,omitempty" jsonschema:"pattern=^[a-z_][a-z0-9_-]{0,31}$"`
	// How Members reach the Gate. tsnet: the Gate is its own tailnet node
	// (yoho-gate-<server>, port 7022) and the Member's tailnet login or tag
	// is the credential, with no OpenSSH involved (ADR 0023). public:
	// OpenSSH with a restricted key per Member (yoho access key add).
	// tailscale: OpenSSH serves the Gate user only to tailnet peers, and the
	// Member's tailnet login or tag is the credential (ADR 0022). Also the
	// default of `yoho access install --network`; unset, install keeps the
	// network of an existing Gate, and a first install picks tsnet.
	GateNetwork string `json:"gate_network,omitempty" jsonschema:"enum=tsnet,enum=public,enum=tailscale"`
	// Host (or host:port) Members connect to. Default: the Server's ssh
	// target; with gate_network: tailscale use the Server's tailnet name or
	// 100.x address, since only tailnet peers reaching a tailnet address get
	// the Gate. With gate_network: tsnet the default is gate_tsnet_hostname
	// (yoho-gate-<server>) on port 7022.
	GateAddress string `json:"gate_address,omitempty" jsonschema:"example=web-1.tail1234.ts.net"`
	// Tailnet hostname of a tsnet Gate's node (gate_network: tsnet).
	// Default yoho-gate-<server>. `yoho access install` names the node with
	// it, and Members connect to it.
	GateTsnetHostname string `json:"gate_tsnet_hostname,omitempty" jsonschema:"pattern=^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$"`
	// Tag of a tsnet Gate's node (gate_network: tsnet). Default
	// tag:yoho-gate. `yoho access install` advertises it, and Members
	// connect only to a tailnet peer that carries it.
	GateTsnetTag string `json:"gate_tsnet_tag,omitempty" jsonschema:"pattern=^tag:[A-Za-z0-9][A-Za-z0-9-]{0,63}$"`
	// Coordination server of the tailnet a tsnet Gate is on, for the
	// Member CLI's own node (headscale); default Tailscale's.
	// TS_CONTROL_URL takes precedence.
	GateTsnetControlURL string `json:"gate_tsnet_control_url,omitempty" jsonschema:"example=https://headscale.example.com"`
	// How the CLI reaches the Destination's Server when it has no direct
	// SSH address, e.g. through a Cloudflare Tunnel. Applies to the operator
	// and the scoped path.
	SSH *DestinationSSH `json:"ssh,omitempty"`
	// IPv4 subnet (CIDR, e.g. 10.200.3.0/24) for the App's compose default
	// network, for Servers whose Docker address pools are exhausted. Applied
	// only when the compose file defines no ipam for that network. Compose
	// runtime only. Changing it on a deployed App is refused (Docker would
	// recreate the network), and Yoho never picks it by itself; a failed
	// deploy suggests a free one.
	Subnet string `json:"subnet,omitempty" jsonschema:"example=10.200.3.0/24"`
	// One-shot cutover from another platform (Coolify, Dokploy, plain
	// compose) run by deploy and apply on this Destination only: stop the
	// old containers, prove the claimed data is free, deploy, then repoint
	// Cloudflare Tunnel ingress. Recorded in <app dir>/cutover.json; undo
	// with `yoho rollback --cutover`. Compose runtime and operator access only.
	Migrate *Migrate `json:"migrate,omitempty"`
	// Optional override of top-level lock_ttl for this Destination (Go
	// duration 30s..24h such as 20m, or 0 to disable automatic expiry).
	LockTTL string `json:"lock_ttl,omitempty" jsonschema:"description=Per-Destination override of lock_ttl (Go duration 30s..24h, or 0 to disable)"`
}

// Migrate is a Destination's one-shot cutover from another platform (ADR 0012).
type Migrate struct {
	// Platform the App comes from: coolify, dokploy or compose. Recorded
	// in the cutover journal; selectors in stop are always explicit.
	From string `json:"from,omitempty" jsonschema:"enum=coolify,enum=dokploy,enum=compose"`
	// Old containers to stop (never remove), matched on the Server.
	Stop MigrateStop `json:"stop" jsonschema:"required"`
	// Data the App reuses: no running container may mount it once stop ran.
	Claim MigrateClaim `json:"claim,omitempty"`
	// Cloudflare Tunnel ingress to repoint to the Proxy after the deploy.
	// Requires proxy.tunnel.token_secret (the tunnel's account and ID).
	Tunnel *MigrateTunnel `json:"tunnel,omitempty"`
	// What to do when a step after stopping fails: restart_old (default)
	// stops this App's Services, starts the old containers again and
	// restores the saved ingress; leave keeps the state for
	// `yoho rollback --cutover` or `yoho deploy --cutover-resume`.
	OnFailure string `json:"on_failure,omitempty" jsonschema:"enum=restart_old,enum=leave"`
}

// MigrateStop selects old containers. A running container matching any
// selector is stopped.
type MigrateStop struct {
	// Compose project of the old stack (label com.docker.compose.project).
	ComposeProject string `json:"compose_project,omitempty"`
	// Docker label filters, key or key=value, e.g. coolify.applicationId=ab12.
	Labels []string `json:"labels,omitempty"`
	// Container names.
	Containers []string `json:"containers,omitempty"`
}

// MigrateClaim is data the App takes over from the old stack.
type MigrateClaim struct {
	// Absolute host paths (bind mounts). A mount of the path, inside it or
	// above it counts.
	Paths []string `json:"paths,omitempty"`
	// Named Docker volumes.
	Volumes []string `json:"volumes,omitempty"`
}

// MigrateTunnel repoints Cloudflare Tunnel ingress rules.
type MigrateTunnel struct {
	// Secret key holding a Cloudflare API token with Cloudflare Tunnel edit
	// permission. Resolved locally, sent only to the Cloudflare API.
	APITokenSecret string `json:"api_token_secret" jsonschema:"required"`
	// Hostnames whose ingress rules get the new service; other rules,
	// including the final catch-all, are kept unchanged.
	Hostnames []string `json:"hostnames" jsonschema:"required,minItems=1"`
	// Service for those rules. Default http://yoho-proxy:80.
	Service string `json:"service,omitempty"`
}

// DefaultMigrateService is where repointed ingress rules send traffic.
const DefaultMigrateService = "http://yoho-proxy:80"

// FailurePolicy returns on_failure with its default.
func (m Migrate) FailurePolicy() string {
	if m.OnFailure == "" {
		return "restart_old"
	}
	return m.OnFailure
}

// TargetService returns service with its default.
func (t MigrateTunnel) TargetService() string {
	if t.Service == "" {
		return DefaultMigrateService
	}
	return t.Service
}

// DestinationSSH routes SSH to a Destination's Server.
type DestinationSSH struct {
	// cloudflare: ssh runs `cloudflared access ssh --hostname HOSTNAME` as
	// its ProxyCommand (a Cloudflare Tunnel ssh:// ingress to the Server's
	// sshd). In CI cloudflared reads TUNNEL_SERVICE_TOKEN_ID and
	// TUNNEL_SERVICE_TOKEN_SECRET.
	Via string `json:"via" jsonschema:"required,enum=cloudflare"`
	// Public hostname of the tunnel's ssh:// ingress, e.g. ssh.example.com.
	Hostname string `json:"hostname" jsonschema:"required"`
}

// Builder controls where images are built.
type Builder struct {
	// local (default), remote (dedicated build Server via ssh), or server
	// (build on the Destination's Server from synced source).
	Location string `json:"location,omitempty" jsonschema:"enum=local,enum=remote,enum=server"`
	// Local build engine: auto (default; Apple container on Apple silicon
	// Macs when installed, else Docker), docker, or container (apple/container).
	Engine string `json:"engine,omitempty" jsonschema:"enum=auto,enum=docker,enum=container"`
	// For location=remote: ssh target of the build machine.
	Remote string `json:"remote,omitempty"`
	// For location=remote: ship images from the Builder straight to the
	// Servers instead of through this machine. auto (default) does so when
	// the Builder can ssh to every Server without a prompt, else falls back;
	// true requires it; false always ships from this machine.
	Direct BuilderDirect `json:"direct,omitempty"`
	// Target platforms, e.g. [linux/amd64]. Default: the Server's arch.
	Platforms []string `json:"platforms,omitempty"`
	// Secret keys passed to buildx as --secret id=KEY,env=KEY.
	Secrets []string `json:"secrets,omitempty"`
	// For location=server: extra rsync exclude patterns, relative to the
	// transfer root (the Yoho file's directory unless build inputs lie
	// outside it). .git and .yoho/secrets* never ship.
	Exclude []string `json:"exclude,omitempty"`
	// For location=server: skip git-ignored paths when syncing source.
	// Default true; false ships them (generated code, vendored artifacts).
	Gitignore *bool `json:"gitignore,omitempty"`
}

// HonorGitignore reports whether server builds skip git-ignored paths.
func (b Builder) HonorGitignore() bool { return b.Gitignore == nil || *b.Gitignore }

// Transport controls how images reach Servers.
type Transport struct {
	// auto (default): pussh, then save|load, then registry.
	Mode string `json:"mode,omitempty" jsonschema:"enum=auto,enum=pussh,enum=load,enum=registry"`
}

// Registry is an optional image registry.
type Registry struct {
	Server   string `json:"server"`
	Username string `json:"username,omitempty"`
	// Secret key holding the password.
	PasswordSecret string `json:"password_secret,omitempty"`
	// Repository prefix, e.g. ghcr.io/me. Images become <prefix>/<app>-<service>.
	Prefix string `json:"prefix,omitempty"`
}

// SecretsConfig declares password-manager references and optional local value
// requirements in addition to the Kamal-style .yoho/secrets dotenv files.
type SecretsConfig struct {
	// Source keys that must resolve locally to a value other than exactly "".
	// Opt-in; whitespace and multiline values are valid. Server-generated
	// keys cannot be declared here. Container aliases are not source keys.
	Nonempty []string `json:"nonempty,omitempty" jsonschema:"uniqueItems=true,pattern=^[A-Za-z_][A-Za-z0-9_]*$,description=Source secret keys required to resolve locally to a nonempty value; whitespace is valid; Server-generated keys are unsupported"`
	// Named providers.
	Providers map[string]SecretProvider `json:"providers,omitempty"`
	// Secret key -> reference resolved through a provider.
	Values map[string]SecretValue `json:"values,omitempty"`
}

// SecretProvider is a password manager or command.
type SecretProvider struct {
	// op (1Password CLI), bw (Bitwarden CLI), bws (Bitwarden Secrets Manager), command.
	Type string `json:"type" jsonschema:"required,enum=op,enum=bw,enum=bws,enum=command"`
	// For type=command: argv; the reference is appended as last argument.
	Command []string `json:"command,omitempty"`
	// Optional account / profile flag passed to the CLI.
	Account string `json:"account,omitempty"`
}

// SecretValue binds a secret key to a provider reference.
type SecretValue struct {
	Provider string `json:"provider" jsonschema:"required"`
	// op://vault/item/field, bw item id or name, bws secret id, or command arg.
	Ref string `json:"ref" jsonschema:"required"`
	// Optional: only for these Destinations.
	Destinations []string `json:"destinations,omitempty"`
}

// ProxyConfig configures the shared Proxy on a Server (kamal-proxy by default,
// or Caddy when kind is caddy).
type ProxyConfig struct {
	// Kind selects the Proxy. Empty means kamal-proxy, so existing files
	// keep today's behavior. caddy runs the pinned caddy:2.11.9-alpine image.
	Kind string `json:"kind,omitempty" jsonschema:"enum=kamal-proxy,enum=caddy,description=Proxy kind on the Server. Default kamal-proxy. caddy runs the pinned caddy:2.11.9-alpine image. The image name must match the kind. Proxy settings are Server-wide: set the same value in every App on a Server"`
	// Image, default basecamp/kamal-proxy:v0.10.5 or caddy:2.11.9-alpine by kind.
	Image string `json:"image,omitempty" jsonschema:"description=Proxy image. Default: the version pinned by this Yoho release for proxy.kind (basecamp/kamal-proxy:v0.10.5, or caddy:2.11.9-alpine). The image name (last path element, without the tag) must match the kind. Pin a tag to adopt a newer or older release. Running yoho-proxy containers are not recreated during deploy/apply/rollback unless --force is passed; run yoho proxy upgrade (or yoho proxy boot) to apply changes (brief proxy downtime; routes are kept). Proxy settings are Server-wide: set the same value in every App on a Server"`
	// Published host ports. Default 80/443. 0 disables publishing that port
	// (e.g. behind Cloudflare Tunnel only).
	HTTPPort  *int `json:"http_port,omitempty"`
	HTTPSPort *int `json:"https_port,omitempty"`
	// Bind address for published ports, e.g. 127.0.0.1. Default all.
	Bind string `json:"bind,omitempty"`
	// Publish kamal-proxy Prometheus metrics on 127.0.0.1 of the Server
	// only, for the traffic panels of `yoho tui` and `yoho ui`. Opt-in.
	Metrics bool `json:"metrics,omitempty" jsonschema:"description=Publish kamal-proxy Prometheus metrics on 127.0.0.1:9188 of the Server only (never public) so yoho tui and yoho ui show per-Service traffic: requests/min, 5xx rate, p50/p95 latency. Proxy settings are Server-wide: run yoho proxy boot (or deploy with --force) to recreate yoho-proxy with the change (brief proxy downtime)"`
	// Client connection timeouts passed to `kamal-proxy run` (v0.10.2+; Go
	// duration such as 120s, or 0 to disable). Omitted keeps kamal-proxy's
	// defaults: read_header_timeout 10s, idle_timeout 60s,
	// request_body_timeout 60s. Behind an external load balancer that keeps
	// idle connections open for 60s or more (e.g. AWS ALB), raise idle_timeout
	// above the load balancer's timeout to avoid keep-alive 502s.
	ReadHeaderTimeout  *string `json:"read_header_timeout,omitempty" jsonschema:"minLength=1,description=Maximum time for a client to send request headers or complete TLS handshake (kamal-proxy --read-header-timeout; Go duration such as 15s, or 0 to disable). Omitted: kamal-proxy default (10s)"`
	IdleTimeout        *string `json:"idle_timeout,omitempty" jsonschema:"minLength=1,description=Maximum time to keep an idle keep-alive connection open between requests (kamal-proxy --idle-timeout; Go duration such as 120s, or 0 to disable). Set above an upstream load balancer's idle timeout (e.g. 120s behind AWS ALB). Omitted: kamal-proxy default (60s)"`
	RequestBodyTimeout *string `json:"request_body_timeout,omitempty" jsonschema:"minLength=1,description=Maximum time to wait for a client to send more of its request body between reads (kamal-proxy --request-body-timeout; Go duration such as 120s, or 0 to disable). Omitted: kamal-proxy default (60s)"`
	// Cloudflare Tunnel in front of the Proxy, managed by Yoho as the
	// yoho-tunnel container. Without token_secret a Quick Tunnel
	// (random *.trycloudflare.com URL, no account) is started.
	Tunnel *TunnelConfig `json:"tunnel,omitempty"`
}

// TunnelConfig configures the managed cloudflared connector.
type TunnelConfig struct {
	// Secret key holding the tunnel token (remotely managed tunnel). Empty: Quick Tunnel.
	TokenSecret string `json:"token_secret,omitempty"`
	// cloudflared image. Default cloudflare/cloudflared pinned by Yoho.
	Image string `json:"image,omitempty"`
	// Connector replicas for zero-downtime cloudflared upgrades. Default 1 (Quick Tunnels support 1).
	Replicas int `json:"replicas,omitempty" jsonschema:"minimum=1"`
	// Secret key holding a Cloudflare API token with Account > Cloudflare
	// Tunnel > Edit, for `yoho tunnel route` and the rollback ingress
	// warning. Resolved locally, sent only to the Cloudflare API. Requires
	// token_secret. Empty: the Destination's migrate.tunnel.api_token_secret.
	APITokenSecret string `json:"api_token_secret,omitempty" jsonschema:"description=Secret key holding a Cloudflare API token (Account > Cloudflare Tunnel > Edit) for yoho tunnel route and the rollback ingress warning; requires token_secret; default migrate.tunnel.api_token_secret"`
}

// BackupsConfig defines Backup Targets and Backup jobs.
type BackupsConfig struct {
	Targets map[string]BackupTarget `json:"targets,omitempty"`
	Jobs    map[string]BackupJob    `json:"jobs,omitempty"`
}

// BackupTarget is where Backups are stored.
type BackupTarget struct {
	// restic (default; repository may be s3:, b2:, sftp:, rclone:, or a path)
	// or archive (tar.gz / zip / 7z files copied to a path or rclone remote).
	Type string `json:"type,omitempty" jsonschema:"enum=restic,enum=archive"`
	// restic repository string, or for archive: local dir or rclone remote:path.
	Repository string `json:"repository" jsonschema:"required"`
	// For archive: tar.gz (default), zip (AES-256), 7z (AES-256).
	Format string `json:"format,omitempty" jsonschema:"enum=tar.gz,enum=zip,enum=7z"`
	// Secret key holding the encryption password (restic repo password or archive password).
	PasswordSecret string `json:"password_secret,omitempty"`
	// Secret keys exported as env for the target (AWS_ACCESS_KEY_ID, B2_ACCOUNT_KEY, RCLONE_CONFIG_*...).
	EnvSecrets []string `json:"env_secrets,omitempty"`
	// Secret key holding rclone.conf section(s) for an rclone remote (OAuth
	// remotes such as OneDrive or Google Drive). Seeded once to a private file
	// on the Server that rclone keeps refreshing tokens in; re-seeded only when
	// the secret changes. Archive rclone remote:path or restic rclone: only.
	RcloneConfigSecret string `json:"rclone_config_secret,omitempty"`
	// Retention: keep last N (archive) or restic forget --keep-last N.
	KeepLast int `json:"keep_last,omitempty"`
	// Retention: keep every Backup taken within this duration of the newest
	// one (restic forget --keep-within), e.g. 30d, 12h, 1y6m. Units y, m
	// (months), d, h. With keep_last, a Backup either rule keeps stays.
	KeepWithin string `json:"keep_within,omitempty" jsonschema:"pattern=^([0-9]+y)?([0-9]+m)?([0-9]+d)?([0-9]+h)?$"`
}

// BackupJob is a scheduled or on-demand Backup of an App's Services.
type BackupJob struct {
	Destination string `json:"destination" jsonschema:"required"`
	// Services to back up; default all Services with x-yoho.backup.
	Services []string `json:"services,omitempty"`
	Target   string   `json:"target" jsonschema:"required"`
	// systemd OnCalendar expression, e.g. "*-*-* 03:00:00". Empty: on demand only.
	Schedule string `json:"schedule,omitempty"`
	// Extra attempts for Scheduled Backups only. Default 0; at most 5.
	// Allowed only for volume-only Backups without dump/pre_backup commands.
	Retries int `json:"retries,omitempty" jsonschema:"minimum=0,maximum=5"`
	// Fixed delay between attempts in seconds; default 30, maximum 300.
	RetryDelaySec int `json:"retry_delay_sec,omitempty" jsonschema:"minimum=0,maximum=300"`
}

// SetupConfig drives `yoho setup` (Server provisioning).
type SetupConfig struct {
	// Deploy user created on the Server. Default: yoho.
	User string `json:"user,omitempty"`
	// Public keys authorized for the deploy user. Default (unset): ~/.ssh/*.pub of the operator. An empty list authorizes no keys.
	AuthorizedKeys []string `json:"authorized_keys,omitempty"`
	// Extra apt packages.
	Packages []string `json:"packages,omitempty"`
	// Firewall (ufw). Default enabled with SSH + Proxy ports.
	Firewall *bool `json:"firewall,omitempty"`
	// Extra TCP ports to allow.
	AllowPorts []int `json:"allow_ports,omitempty"`
	// unattended-upgrades. Default true.
	AutoUpdates *bool `json:"auto_updates,omitempty"`
	// Swap size, e.g. 2G. Empty: no change.
	Swap string `json:"swap,omitempty"`
	// Timezone, e.g. UTC.
	Timezone string `json:"timezone,omitempty"`
}

// HooksConfig locates Hooks. Default directory .yoho/hooks.
type HooksConfig struct {
	Path string `json:"path,omitempty"`
}

// ServiceExt is the `x-yoho` extension on a compose Service.
type ServiceExt struct {
	// Route this Service through the Proxy for zero-downtime cutover.
	Proxy *ServiceProxy `json:"proxy,omitempty"`
	// Stateful Services own data, are pinned to one Server, and are
	// recreated (stop-first), never scaled.
	Stateful bool `json:"stateful,omitempty"`
	// Secrets this Service receives. Map form {CONTAINER_NAME: SECRET_KEY}
	// or list form ["KEY", "CONTAINER_NAME:SECRET_KEY"]. Decoded by SecretRefs.
	Secrets SecretRefs `json:"secrets,omitempty"`
	// Deliver secrets as env (env_file) instead of files. Default files.
	SecretsAsEnv bool `json:"secrets_as_env,omitempty"`
	// Secrets generated once on the Server: {NAME: kind}, kind one of
	// password32, password64, hex32, hex64, base64_32, base64_64.
	Generate map[string]string `json:"generate,omitempty"`
	// How `yoho secrets rotate --generated NAME` applies a new value of a
	// secret this Service generates, before its consumers restart:
	// {NAME: {strategy, user, command}}. Default: postgres for
	// POSTGRES_PASSWORD, mysql for MYSQL_/MARIADB_ (ROOT_)PASSWORD, none for
	// other keys of non-database, non-stateful Services.
	Rotate map[string]GeneratedRotate `json:"rotate,omitempty" jsonschema:"description=How yoho secrets rotate --generated NAME applies a new value of a secret this Service generates before its consumers restart; keyed by generated secret NAME. Default: postgres for POSTGRES_PASSWORD; mysql for MYSQL_/MARIADB_ (ROOT_)PASSWORD; none for other keys of non-database non-stateful Services"`
	// Command run in a one-off container from the new image before cutover
	// (e.g. migrations). Failure aborts the deploy.
	ReleaseCommand []string `json:"release_command,omitempty"`
	// Check run from the Server against each container after a deploy, for
	// Services the Proxy does not route (WebSocket, raw TCP, internal HTTP).
	// A failing check fails the deploy.
	Check  *ServiceCheck  `json:"check,omitempty"`
	Backup *ServiceBackup `json:"backup,omitempty"`
	// Swarm only: route the Proxy to individual tasks (dnsrr) for strict draining.
	StrictDrain bool `json:"strict_drain,omitempty"`
	// Reserved for Roles: address other Servers use to reach this Service.
	Endpoint string `json:"endpoint,omitempty"`
	// Per-Server environment keyed by Server tag or Server name, applied in
	// the Server's tag order, then its name; later wins, and both win over
	// Compose environment. Compose runtime and operator access only.
	Tags map[string]ServiceTag `json:"tags,omitempty"`
}

// ServiceTag is the per-Server override for one tag or Server name.
type ServiceTag struct {
	// Environment set on this Service on matching Servers.
	Env map[string]string `json:"env,omitempty"`
}

// ServiceCheck is a post-deploy readiness check of a Service the Proxy does
// not route. Yoho runs it from the Server against each container's address
// on a compose network, after the container is running (and healthy, when
// it has a Docker healthcheck), and retries until Timeout. `yoho app ps`
// and the dashboards run it once to show each container's check result.
type ServiceCheck struct {
	// tcp: the port accepts a connection. http: GET path answers 200-399
	// (redirects are not followed). websocket: the upgrade to path answers
	// 101 with a valid Sec-WebSocket-Accept.
	Type string `json:"type" jsonschema:"required,enum=tcp,enum=http,enum=websocket,description=tcp: the port accepts a connection; http: GET path answers 200-399 (redirects are not followed); websocket: the upgrade handshake to path answers 101"`
	// Container port.
	Port int `json:"port" jsonschema:"required,minimum=1,maximum=65535,description=Container port the check connects to"`
	// Request path for http and websocket. Default /.
	Path string `json:"path,omitempty" jsonschema:"pattern=^/,description=Request path (and query) for http and websocket checks. Default /"`
	// Host header for http and websocket. Default localhost.
	Host string `json:"host,omitempty" jsonschema:"description=Host header for http and websocket checks. Default localhost"`
	// How long a deploy retries the check (Go duration). Default 30s, at most 10m.
	Timeout string `json:"timeout,omitempty" jsonschema:"minLength=1,description=How long a deploy retries the check before it fails (Go duration such as 30s or 2m). Default 30s; at most 10m"`
}

// GeneratedRotate says how a new value of a generated secret reaches the
// database (or other system) that stores the old one.
type GeneratedRotate struct {
	// postgres: ALTER ROLE through psql in this Service's container.
	// mysql: ALTER USER through mysql/mariadb in this Service's container.
	// command: run Command in this Service's container with the current and
	// new value on stdin (two lines). none: only swap the value and restart.
	Strategy string `json:"strategy" jsonschema:"required,enum=postgres,enum=mysql,enum=command,enum=none,description=postgres: ALTER ROLE through psql in this Service's container; mysql: ALTER USER through mysql/mariadb; command: run command with the current and new value on stdin (two lines); none: only swap the value and restart (the Service re-reads it on start)"`
	// Database role (postgres, mysql). Default: POSTGRES_USER or postgres;
	// root for *_ROOT_PASSWORD, else MYSQL_USER / MARIADB_USER.
	User string `json:"user,omitempty" jsonschema:"description=Database role for strategy postgres or mysql. Default: POSTGRES_USER or postgres; root for *_ROOT_PASSWORD; else MYSQL_USER / MARIADB_USER"`
	// Command for strategy command, run with docker exec -i. It must be
	// idempotent: Yoho may run it again with the same values.
	Command []string `json:"command,omitempty" jsonschema:"description=Command for strategy command; run with docker exec -i in this Service's container. Must be idempotent: Yoho may run it again with the same values"`
}

// ServiceProxy configures how the Proxy routes to a Service.
type ServiceProxy struct {
	// Hostnames routed to this Service. Empty: catch-all.
	Hosts []string `json:"hosts,omitempty"`
	// Path prefixes routed to this Service (kamal-proxy --path-prefix).
	// Empty or omitted serves the root path "/".
	PathPrefixes []string `json:"path_prefixes,omitempty" jsonschema:"description=Path prefixes routed to this Service (e.g. /v1, /healthz, /mcp). Empty serves the root path /"`
	// Strip the matched path prefix before forwarding to the Service
	// (kamal-proxy --strip-path-prefix). Omitted defaults to true.
	StripPathPrefix *bool `json:"strip_path_prefix,omitempty" jsonschema:"description=Strip the matched path_prefix before forwarding to the Service. Default: true (matches kamal-proxy); set false to forward the full path"`
	// Container port. Default 80.
	Port int `json:"port,omitempty"`
	// Health check path. Default /up.
	HealthPath string `json:"health_path,omitempty"`
	// Proxy HTTP probe port. Omitted: use the traffic target's port.
	HealthPort *int `json:"health_port,omitempty" jsonschema:"minimum=1,maximum=65535,description=Proxy HTTP probe port; omitted uses the traffic target port"`
	// Timeout for each Proxy HTTP probe (Go duration, e.g. 2s or 500ms).
	// Omitted: use the pinned Proxy default; not the deploy deadline or Docker healthcheck timeout.
	HealthTimeout *string `json:"health_timeout,omitempty" jsonschema:"minLength=1,description=Positive Go duration per Proxy HTTP probe (e.g. 750ms or 2s); omitted uses the pinned Proxy default; separate from deploy_timeout and Docker healthcheck"`
	// Terminate TLS with Let's Encrypt in the Proxy. Off behind Cloudflare Tunnel.
	TLS bool `json:"tls,omitempty"`
	// SSL explicitly selects Proxy TLS; ssl:false is required for Roles with an external TLS load balancer.
	SSL *bool `json:"ssl,omitempty"`
	// Use untrusted Let's Encrypt staging certificates for trials. Requires TLS.
	TLSStaging bool `json:"tls_staging,omitempty" jsonschema:"description=Use the Let's Encrypt staging directory for untrusted trial certificates; requires tls: true"`
	// Customer-owned hostnames: on-demand Let's Encrypt via kamal-proxy
	// --tls-on-demand-url. Requires tls and cannot be combined with hosts
	// (the route is a catch-all; known hostnames belong on another Service
	// or in the App's allow check).
	CustomDomains *CustomDomains `json:"custom_domains,omitempty"`
	// Seconds to wait for the new container to become healthy. Default 30.
	DeployTimeout int `json:"deploy_timeout,omitempty"`
	// Seconds to drain the old container. Default 30.
	DrainTimeout int `json:"drain_timeout,omitempty"`
	// Seconds the Proxy waits for the Service to send response headers
	// (kamal-proxy --target-timeout). Omitted: pinned kamal-proxy default (30s).
	// A response body that streams after its headers is not cut off.
	ResponseTimeout *int `json:"response_timeout,omitempty" jsonschema:"minimum=1,description=Seconds the Proxy waits for the Service to send response headers (kamal-proxy --target-timeout); omitted uses the pinned kamal-proxy default of 30s; a body that streams after its headers is not cut off"`
	// Request and response buffering in the Proxy. Omitted: no buffering
	// (the kamal-proxy default; Kamal turns buffering on by default).
	Buffering *ProxyBuffering `json:"buffering,omitempty"`
}

// ProxyBuffering maps to kamal-proxy --buffer-* and --max-*-body. Omitted
// fields keep the pinned kamal-proxy defaults: no buffering, unlimited bodies,
// 1 MiB memory buffer.
type ProxyBuffering struct {
	// Read the whole request before forwarding (kamal-proxy --buffer-requests).
	Requests *bool `json:"requests,omitempty" jsonschema:"description=Read the whole request before forwarding it to the Service (kamal-proxy --buffer-requests). Default: false"`
	// Read the whole response before sending it (kamal-proxy --buffer-responses).
	// Keep false for streams, Server-Sent Events and large downloads.
	Responses *bool `json:"responses,omitempty" jsonschema:"description=Read the whole response before sending it to the client (kamal-proxy --buffer-responses). Default: false; keep false for streams and large downloads"`
	// Maximum request body bytes when request buffering is on. 0: unlimited.
	MaxRequestBody *int64 `json:"max_request_body,omitempty" jsonschema:"minimum=0,description=Maximum request body in bytes when requests is true (kamal-proxy --max-request-body). 0 or omitted: unlimited"`
	// Maximum response body bytes when response buffering is on. 0: unlimited.
	MaxResponseBody *int64 `json:"max_response_body,omitempty" jsonschema:"minimum=0,description=Maximum response body in bytes when responses is true (kamal-proxy --max-response-body). 0 or omitted: unlimited"`
	// Bytes held in memory before the buffer spills to disk. Omitted: 1 MiB.
	Memory *int64 `json:"memory,omitempty" jsonschema:"minimum=1,description=Bytes held in memory before a buffer spills to disk (kamal-proxy --buffer-memory). Omitted: 1048576"`
}

// CustomDomains issues TLS certificates for hostnames the App approves,
// without listing them on the route or redeploying when a customer adds one.
type CustomDomains struct {
	// Path on this Service (e.g. /custom-domains/allow) or an absolute
	// http(s) URL. kamal-proxy GETs it with ?host= before issuing a
	// certificate. HTTP 200 allows; any other status denies. Checks time
	// out after 2s. A path is routed through the Service; a URL is called
	// directly.
	Allow string `json:"allow,omitempty" jsonschema:"minLength=1,description=Path on this Service (e.g. /custom-domains/allow) or absolute http(s) URL; kamal-proxy GETs it with ?host= and issues a certificate only on HTTP 200"`
}

// ServiceBackup defines what a Backup copies for a Service.
type ServiceBackup struct {
	// Named volumes (compose keys) to archive.
	Volumes []string `json:"volumes,omitempty"`
	// Command run inside the container whose stdout is a dump, e.g.
	// ["pg_dump", "-U", "app", "app"].
	Dump []string `json:"dump,omitempty"`
	// Command run inside the container before copying volumes. When absent
	// and Volumes are set, the container is paused during the copy.
	PreBackup []string `json:"pre_backup,omitempty"`
	// Command run inside the container after a restore.
	PostRestore []string `json:"post_restore,omitempty"`
	// Command run inside the container with the dump on stdin to restore it,
	// e.g. ["psql", "-U", "app", "app"]. Empty: dumps are kept on the Server.
	RestoreDump []string `json:"restore_dump,omitempty"`
	// Command run inside the Service's container by `yoho backup drill`
	// after the restored copy is healthy, e.g. ["psql", "-U", "app", "-c",
	// "select count(*) from orders"]. A nonzero exit fails the drill.
	Verify []string `json:"verify,omitempty" jsonschema:"description=Command run inside the Service's container by yoho backup drill after the restored copy is healthy (e.g. psql -c 'select count(*) from orders'); a nonzero exit fails the drill"`
}

// SecretRef maps a name seen by the container to a secret key.
type SecretRef struct {
	Name string // inside the container
	Key  string // in .yoho/secrets / providers
}

// SecretRefs accepts map or list form; see ServiceExt.Secrets.
type SecretRefs []SecretRef

// PreviewsConfig derives ephemeral Destinations from one configured template.
type PreviewsConfig struct {
	From      string `json:"from" jsonschema:"required"`
	Host      string `json:"host" jsonschema:"required"`
	MaxActive int    `json:"max_active,omitempty" jsonschema:"minimum=0"`
}

// NetworkConfig opts Servers into a Yoho-managed private network.
type NetworkConfig struct {
	Mesh   string `json:"mesh,omitempty" jsonschema:"enum=none,enum=wireguard"`
	Subnet string `json:"subnet,omitempty"`
	Port   int    `json:"port,omitempty" jsonschema:"minimum=1,maximum=65535"`
}

// EffectivePrivateAddress prefers the assigned mesh address when enabled.
// Callers must refuse a missing allocation when the mesh is enabled.
func (s Server) EffectivePrivateAddress(meshAddress string) string {
	if meshAddress != "" {
		return meshAddress
	}
	return s.PrivateAddress
}

// Clone returns a deep copy of b, or nil.
// An empty block is nil: it sets nothing, so it must not change the plan.
func (b *ProxyBuffering) Clone() *ProxyBuffering {
	if b == nil || *b == (ProxyBuffering{}) {
		return nil
	}
	c := ProxyBuffering{}
	if b.Requests != nil {
		v := *b.Requests
		c.Requests = &v
	}
	if b.Responses != nil {
		v := *b.Responses
		c.Responses = &v
	}
	if b.MaxRequestBody != nil {
		v := *b.MaxRequestBody
		c.MaxRequestBody = &v
	}
	if b.MaxResponseBody != nil {
		v := *b.MaxResponseBody
		c.MaxResponseBody = &v
	}
	if b.Memory != nil {
		v := *b.Memory
		c.Memory = &v
	}
	return &c
}
