// Package plan is the contract between the CLI orchestrator and the
// runtimes (compose, swarm). The CLI loads config, compose, secrets, builds
// and ships images, then hands a Deploy to a Runtime.
package plan

import (
	"context"
	"io"

	"github.com/compose-spec/compose-go/v2/types"

	"github.com/yoho-build/yoho/internal/config"
	"github.com/yoho-build/yoho/internal/release"
	"github.com/yoho-build/yoho/internal/remote"
)

// HookFunc runs the named Hook (pre-deploy, post-deploy, ...) with extra env.
// A nil HookFunc means no Hooks.
type HookFunc func(ctx context.Context, name string, env map[string]string) error

// Deploy is everything a Runtime needs to deploy one App to one Destination.
type Deploy struct {
	GeneratedOwners     map[string]string
	StrictSecretRefs    bool
	SkipReleaseCommands bool
	ServiceMove         bool
	Roles               config.Destination
	PrivateAddresses    map[string]string

	App         string
	Destination string
	Version     string
	Performer   string
	OperationID string
	OnService   func(context.Context, string, string)

	// Servers of the Destination, same order as config. compose: exactly one.
	// swarm: first is the manager.
	Servers []NamedHost

	// Loaded compose project. Service images are already set to the built or
	// pulled references for this Version; `build:` sections are removed.
	Project *types.Project
	// x-yoho per Service name.
	Ext map[string]config.ServiceExt
	// Services Yoho built (or would build) an image for in this Release;
	// the others run pulled images. Recorded in Release.Built.
	Built []string

	// Resolved secret values per Service: Service -> container name -> value.
	// Only what each Service declared in x-yoho.secrets.
	ServiceSecrets map[string]map[string]string
	// Secret name -> provider reference (for audit), when known.
	SecretRefs map[string]string

	// Non-secret interpolation env for compose (Destination.env).
	Env map[string]string
	// Subnet pins the compose default network (Destination.subnet).
	Subnet string

	// Registry, when configured (swarm: --with-registry-auth).
	Registry *config.Registry
	Proxy    config.ProxyConfig
	// ForceProxy allows deploy, apply and rollback to recreate an existing
	// shared Proxy when its image or configuration differs (brief proxy
	// downtime for every App on the Server). Always false for scoped deploys.
	ForceProxy bool
	// ForceProxyServers, when non-nil (saved plans), restricts ForceProxy
	// recreation to the exact Servers whose approved plan replaced the Proxy.
	ForceProxyServers map[string]bool
	// ForceProxyDowngradeServers, when ForceProxyServers is non-nil, lists the
	// exact Servers whose approved plan explicitly approved a Proxy downgrade.
	ForceProxyDowngradeServers map[string]bool
	// ApprovedProxyImages, when set for a Server (saved plans), binds Proxy
	// replacement/downgrade to that exact inspected source image under the
	// Server-wide Proxy lock.
	ApprovedProxyImages map[string]string
	RetainReleases      int
	Hook                HookFunc

	// Refreshed records a rebuild with newer base images and no layer cache.
	Refreshed bool

	// Cutover is the id of the migration cutover this deploy performs, or
	// "". Recorded in the Release.
	Cutover string

	// Out receives progress output. Already wrapped by the secrets redactor.
	Out io.Writer

	// Scoped is set by the Gate for a Member's deploy or rollback (ADR
	// 0011); nil for the operator.
	Scoped *Scoped

	// Restart, when non-empty, restarts only these Services through the
	// usual zero-downtime cutover. Other Services stay running. The compiled
	// compose and Release still describe the whole App. Used by
	// `yoho secrets rotate`. An empty list is treated as unset (every Service).
	Restart []string
	// RestartFrom is the Release a Restart compared secrets against. Under
	// the deploy lock the runtime refuses if it is no longer current, and
	// Compose restores its image IDs.
	RestartFrom *release.Release

	// RollbackReleaseSecrets makes Rollback run the target Release with its
	// own secrets generation (--with-release-secrets). By default a
	// rollback keeps the current Release's secret values and generated
	// values, so rotated secrets never come back.
	RollbackReleaseSecrets bool

	// PinCommit ensures the Destination lock is pinned (<lock>/committing)
	// before irreversible runtime/metadata writes. Optional; nil when TTL is off.
	PinCommit func(context.Context) error
	// OnIrreversible is called before the first irreversible rollout step
	// (release_command, Proxy route switch, live Service replacement, orphan
	// container removal, or stale route removal).
	OnIrreversible func()
	// OnCommitted is called for each Server immediately after its Release
	// record and `current` symlink are updated.
	OnCommitted func(server string)
	// OnImageRestore reports whether RestoreVersionImages succeeded on server
	// during failure recovery.
	OnImageRestore func(server string, ok bool)
	// OnCandidateCleanup reports whether candidate container cleanup succeeded
	// on server during failure recovery.
	OnCandidateCleanup func(server string, ok bool)
	// BeginRecovery atomically fences off forward writers on server (rotating
	// the lock token under the Destination gate only when writers/ is empty)
	// and returns a recovery-authorized GuardedHost, or (nil, false) when
	// forward writer completion cannot be confirmed.
	BeginRecovery func(ctx context.Context, server string) (remote.Host, bool)
}

// ShouldForceProxy reports whether this Deploy permits recreating the shared
// Proxy on server (and whether a downgrade is also permitted). Saved plans
// narrow ForceProxy to only the Servers whose approved plan replaced the Proxy
// and allow downgrade only when the approved plan explicitly planned one.
func (d *Deploy) ShouldForceProxy(server string) (recreate, allowDowngrade bool) {
	if !d.ForceProxy {
		return false, false
	}
	if d.ForceProxyServers != nil {
		if !d.ForceProxyServers[server] {
			return false, false
		}
		return true, d.ForceProxyDowngradeServers[server]
	}
	return true, true
}

// ApprovedProxyImage returns the approved source Proxy image for server when
// a saved plan bound replacement to an exact inspected image, or "".
func (d *Deploy) ApprovedProxyImage(server string) string {
	if d.ApprovedProxyImages == nil {
		return ""
	}
	return d.ApprovedProxyImages[server]
}

// Scoped is what the Gate adds to a runtime deploy or rollback.
type Scoped struct {
	// PID and Boot (the kernel boot id) identify the Gate process in the
	// lock, so a later Gate run can clear the lock of one that died.
	PID  int
	Boot string
	// ProxyNetwork replaces the shared Proxy network: the App's proxied
	// Services join this network of their own, which the runtime creates
	// and connects the Proxy to, instead of the network every App shares.
	ProxyNetwork string
	// Vet re-checks a Release before a rollback, inside the lock: its
	// compiled compose.yaml and Release record. An error refuses it.
	Vet func(compose []byte, rel *release.Release) error
}

// NamedHost pairs a Server's config with an open Host.
type NamedHost struct {
	Name   string
	Server config.Server
	Host   remote.Host
}

// Runtime deploys and rolls back Apps on Servers.
type Runtime interface {
	// Deploy performs a zero-downtime deploy and returns the Release record
	// written on the Server(s).
	Deploy(ctx context.Context, d *Deploy) (*release.Release, error)
	// Rollback redeploys a previous Release (by version) without rebuilding.
	Rollback(ctx context.Context, d *Deploy, version string) (*release.Release, error)
	// Releases lists Releases on the (first) Server, newest first.
	Releases(ctx context.Context, d *Deploy) ([]release.Release, error)
}

// Action is what apply would do to one resource (Terraform-style).
type Action string

const (
	ActionCreate  Action = "create"
	ActionUpdate  Action = "update"  // in place, zero-downtime (proxied) or no restart
	ActionReplace Action = "replace" // stop then start (Stateful / non-proxied Services)
	ActionDelete  Action = "delete"
	ActionNoop    Action = "noop"
)

// Change is one planned change.
type Change struct {
	// Kind: service, route, proxy, tunnel, job, secret, network.
	Kind    string   `json:"kind"`
	Name    string   `json:"name"`
	Server  string   `json:"server,omitempty"`
	Action  Action   `json:"action"`
	Reasons []string `json:"reasons,omitempty"` // e.g. "image yoho/web:f4e6 → d459", "secrets changed"
	// Downtime is true when apply interrupts this resource (replace of a non-proxied Service).
	Downtime bool `json:"downtime,omitempty"`
	// Stopped marks a Service `yoho app stop` keeps down; apply leaves it
	// down until `yoho app start`.
	Stopped bool `json:"stopped,omitempty"`
}

// Planner computes changes without modifying the Server (read-only).
// Runtimes implement it; images are not built, Deploy.Project images are the
// refs the Version would produce.
type Planner interface {
	Diff(ctx context.Context, d *Deploy) ([]Change, error)
}
