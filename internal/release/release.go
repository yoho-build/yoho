// Package release defines the Release record and the on-Server layout.
//
// Layout (owned by the deploy user, dirs 0700):
//
//	<root>/apps/<app>/<destination>/    the canonical App directory (AppDir)
//	  .yoho-app.json                ownership marker {"app","destination"} (0600)
//	  lock/                         deploy/backup lock (mkdir-based), lock/info.json
//	  releases/<version>/compose.yaml   compiled, contains no secret values
//	  releases/<version>/release.json   this Release record
//	  releases/<version>/compose.release.yaml  compiled file as first deployed, kept when
//	                                a rollback re-pointed compose.yaml at the current secrets
//	  current -> releases/<version>
//	  secrets/<generation>/<NAME>   0444 files inside 0700 dirs (bind-mounted)
//	  secrets/<generation>/<service>.env  env_file fallback (0600)
//	  generated/<NAME>              secrets generated once on the Server (0600)
//	  hmac.key                      audit fingerprint key (0600)
//	  cutover.json                  one-shot migration cutover Journal (0600, ADR 0012)
//	  source/                       seed copy of the last synced build inputs (builder.location=server, 0700)
//	  source.run-<id>/source/       one build's synced inputs, inside a private 0700 dir
//	<root>/appdirs/<app>/app.gate/         App gate: app_dir migrations, retention scans
//	<root>/appdirs/<app>/d/<destination>/  App directory coordination (never moves):
//	  gate/                         Destination gate, held briefly by every lock taker
//	  migrate.json                  app_dir migration journal {"kind","from","to"} (0600)
//	  link.tmp                      temporary symlink published over the canonical path
//	<root>/backups/<app>/<destination>/   local Backup spool (0700)
//	<root>/audit/<app>/<destination>.log  operator audit log (0600 in 0700 dirs; outside the App directory so `remove` keeps it; rotates to .log.1, .log.2)
//	<root>/jobs/<app>-<destination>-<job>.json   Scheduled Job specs
//
// <root> is Root, /var/lib/yoho by default.
//
// With a Destination's app_dir set, the canonical App directory is a
// symlink to app_dir (owned by the deploy user, app_dir marked with
// .yoho-app.json), and the files above live in app_dir. Every path builder
// here, Release records and compiled compose files keep the canonical path,
// so readers that glob <root>/apps/<app>/* still see every Destination.
package release

import (
	"path"
	"time"

	"github.com/yoho-build/yoho/internal/config"
	"github.com/yoho-build/yoho/internal/proxy/spec"
)

// Root is the base directory on the Server being operated on. Configurable
// per Server (config.Server.Root) because Servers without passwordless sudo
// cannot use /var/lib; the CLI sets it before operating on a Server.
// All Servers of one Destination must share the same Root.
var Root = DefaultRoot

// DefaultRoot is used when config.Server.Root is empty.
const DefaultRoot = "/var/lib/yoho"

// OwnershipError reports a name (compose project, Proxy route, Scheduled Job
// unit) that another App or Destination already uses on the Server. The names
// join App and Destination with '-', so App foo-bar / prod and App foo /
// bar-prod collide.
type OwnershipError struct{ Msg string }

func (e *OwnershipError) Error() string { return e.Msg }

// AppDir is the per-App, per-Destination directory on a Server.
func AppDir(app, destination string) string {
	return path.Join(Root, "apps", app, destination)
}

// Dir is a Release directory.
func Dir(app, destination, version string) string {
	return path.Join(AppDir(app, destination), "releases", version)
}

// SecretsDir is a secrets generation directory.
func SecretsDir(app, destination, generation string) string {
	return path.Join(AppDir(app, destination), "secrets", generation)
}

// AppDirsDir is <root>/appdirs: App directory coordination (gates, the
// app_dir migration journal). Never inside a Destination directory.
func AppDirsDir() string { return path.Join(Root, "appdirs") }

// BackupDir is the local Backup spool.
func BackupDir(app, destination string) string {
	return path.Join(Root, "backups", app, destination)
}

// JobsDir holds Scheduled Job specs.
func JobsDir() string { return path.Join(Root, "jobs") }

// ProjectName is the compose project / swarm stack name.
func ProjectName(app, destination string) string {
	return "yoho-" + app + "-" + destination
}

// Release records one deploy of an App to a Server.
type Release struct {
	GeneratedOwners map[string]string            `json:"generated_owners,omitempty"`
	Roles           map[string]config.Role       `json:"roles,omitempty"`
	Connections     map[string]config.Connection `json:"connections,omitempty"`
	OperationID     string                       `json:"operation_id,omitempty"`
	App             string                       `json:"app"`
	Destination     string                       `json:"destination"`
	Server          string                       `json:"server"`
	Version         string                       `json:"version"`
	Runtime         string                       `json:"runtime"` // compose | swarm
	Role            string                       `json:"role"`    // "all" until Roles exist
	DeployedAt      time.Time                    `json:"deployed_at"`
	Performer       string                       `json:"performer"`
	// Service -> image reference actually deployed (tag@digest when known).
	Images map[string]string `json:"images"`
	// Service -> local image ID on the Server when the Release was
	// deployed. Tags are mutable (one Version built per Destination shares
	// a tag; upstream tags move), so rollback re-points Yoho-built tags at
	// these IDs and image pruning keeps them.
	ImageIDs map[string]string `json:"image_ids,omitempty"`
	// Services whose image Yoho built for this Release (possibly none: an
	// empty list, not absent). Only those are re-tagged on rollback. Absent
	// in records from before this field; rollback then goes by image name.
	Built []string `json:"built"`
	// Secrets generation directory name used by this Release.
	SecretsGeneration string `json:"secrets_generation"`
	// RollbackSecrets is set when a rollback recorded this Release: whose
	// secret values it runs with, "current" (the Release that was current
	// then, the default) or "release" (its own, --with-release-secrets).
	// SecretsFrom names the generation those values came from.
	RollbackSecrets string `json:"rollback_secrets,omitempty"`
	SecretsFrom     string `json:"secrets_from,omitempty"`
	// BaseComposeSHA256 and BaseSecretsGeneration describe the Release as
	// first deployed, when a rollback with the current secrets re-pointed
	// compose.yaml at another generation: compose.release.yaml keeps the
	// original compiled file, which --with-release-secrets and the Gate's
	// rollback check use.
	BaseComposeSHA256     string                 `json:"base_compose_sha256,omitempty"`
	BaseSecretsGeneration string                 `json:"base_secrets_generation,omitempty"`
	BaseSecrets           map[string]SecretAudit `json:"base_secrets,omitempty"`
	// Secret name -> fingerprint (HMAC-SHA256 truncated, keyed per Destination)
	// plus provider reference. Never the value.
	Secrets map[string]SecretAudit `json:"secrets,omitempty"`
	// Content hashes of the App files (files/<hash>) this Release mounts.
	Files []string `json:"files,omitempty"`
	// SHA-256 of the compiled compose file.
	ComposeSHA256 string `json:"compose_sha256"`
	Status        string `json:"status"` // deployed | failed | rolled_back
	// Refreshed records a rebuild with newer base images and no layer cache.
	Refreshed bool `json:"refreshed,omitempty"`

	// Cutover is the id of the one-shot migration cutover (ADR 0012) this
	// Release performed; its Journal is <app dir>/cutover.json.
	Cutover string `json:"cutover,omitempty"`
	// ProxyRoutes is the full route policy of each proxied Service.
	// Targets stay empty; a kind switch fills them from the live Proxy.
	ProxyRoutes map[string]spec.Route `json:"proxy_routes,omitempty"`
}

// SecretAudit is the audit record of one secret in a Release.
type SecretAudit struct {
	Ref         string `json:"ref,omitempty"`
	Fingerprint string `json:"fingerprint"`
}

// AccessDir holds the scoped-access state of an App Destination: Members
// and their verbs, operator settings for Gate deploys, and the audit log.
// Root-owned; the Gate reads it as root, Members cannot.
func AccessDir(app, destination string) string {
	return path.Join(AppDir(app, destination), "access")
}

// AccessSecretsFile names the secrets generation scoped deploys read (the
// last `yoho access secrets push`). Owned by the deploy user so pruning,
// which runs as that user, keeps the generation it names.
func AccessSecretsFile(app, destination string) string {
	return path.Join(AppDir(app, destination), "access-secrets")
}
