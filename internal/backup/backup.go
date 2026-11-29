// Package backup takes, lists and restores Backups of an App's Services on a
// Server, following the ONCE contract: dump, then pre-backup command or
// `docker pause` while volumes are copied, then post-restore command.
//
// Everything runs through a remote.Host, so the same code works over SSH
// from the operator's machine and with remote.Local inside a Scheduled Job.
// Only Docker is required on the Server: tar, restic, rclone and 7-Zip run
// in helper containers when not installed.
package backup

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/yoho-build/yoho/internal/config"
	"github.com/yoho-build/yoho/internal/release"
	"github.com/yoho-build/yoho/internal/remote"
	"github.com/yoho-build/yoho/internal/secrets"
	"go.yaml.in/yaml/v3"
)

// Helper images. Pinned so Backups are reproducible; override in tests or
// when mirroring images.
var (
	HelperImage   = "alpine:3.22"
	ResticImage   = "restic/restic:0.18.0"
	RcloneImage   = "rclone/rclone:1.71"
	SevenZipImage = "crazymax/7zip:latest" // TODO: pin a digest once verified.
)

// LockFunc takes the Destination lock shared with deploys. The returned
// unlock is always called, with a context that is not cancelled.
type LockFunc func(ctx context.Context) (unlock func(ctx context.Context) error, err error)

// UnsafeToRetry reports uncertain cleanup/storage outcomes that Scheduled Jobs
// must never automatically repeat, even with opt-in retries.
func UnsafeToRetry(err error) bool {
	var unsafe *retryUnsafeError
	return errors.As(err, &unsafe)
}

type retryUnsafeError struct{ error }

func (e *retryUnsafeError) Unwrap() error { return e.error }

// RunOptions describes one Backup.
type RunOptions struct {
	App         string
	Destination string
	// Compose project; default release.ProjectName(App, Destination).
	Project  string
	Services map[string]config.ServiceBackup
	Target   config.BackupTarget
	// Resolved Target.PasswordSecret value; empty when none.
	Password string
	// TargetName is the Backup Target's name in the Yoho file. The
	// unencrypted-target warning uses it. Empty falls back to the repository.
	TargetName string
	// Resolved Target.EnvSecrets values (name -> value).
	TargetEnv map[string]string
	// Resolved Target.RcloneConfigSecret value. Set: seed the persistent
	// rclone config when it changed. Empty (Scheduled Jobs): use the seeded
	// file as rclone left it.
	RcloneConfig string
	Host         remote.Host
	Out          io.Writer
	Lock         LockFunc
	YohoVersion  string
	// Now is overridable for tests.
	Now func() time.Time
	// Runtime is "compose" (default) or "swarm". On swarm, the Service's
	// container is the running task on this host and volumes are stack
	// volumes named <project>_<volume>. Stateful Services are pinned to the
	// first Server, which is the host the CLI connects for Backups.
	Runtime string
	// Leftovers, when set, is called (with the lock held) with the drill
	// projects and drill/restore staging that killed or interrupted runs
	// left on the Server.
	Leftovers func(Leftovers)
}

// Result describes a stored Backup.
type Result struct {
	// restic snapshot id or archive file name.
	ID       string
	Size     int64
	Duration time.Duration
	// restic, or archive:<format>.
	Method string
}

// Manifest is written as manifest.json into every Backup.
type Manifest struct {
	Server      string                     `json:"server,omitempty"`
	App         string                     `json:"app"`
	Destination string                     `json:"destination"`
	Project     string                     `json:"project"`
	Version     string                     `json:"version,omitempty"`
	CreatedAt   time.Time                  `json:"created_at"`
	YohoVersion string                     `json:"yoho_version,omitempty"`
	Services    map[string]ManifestService `json:"services"`
	// GeneratedSecrets are x-yoho.generate names included as
	// yoho-generated/<NAME>. Set only when the target encrypts at rest.
	// Never values.
	GeneratedSecrets []string `json:"generated_secrets,omitempty"`
}

// ManifestService records what was captured for one Service.
type ManifestService struct {
	// Compose volume key -> archive file name inside the Backup.
	Volumes map[string]string `json:"volumes,omitempty"`
	// Dump file name inside the Backup.
	Dump string `json:"dump,omitempty"`
	// How the Service was quiesced: pre_backup, pause or none.
	Quiesce string `json:"quiesce"`
}

const (
	cleanupTimeout = 2 * time.Minute
	unpauseTimeout = time.Minute
	tsLayout       = "20060102T150405Z"
)

var (
	envNameRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	nameRe    = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]*$`)
)

// Run takes a Backup and stores it in the Backup Target. The staging
// directory is always removed and paused containers are always unpaused,
// also on error or cancellation.
func Run(ctx context.Context, o RunOptions) (res *Result, err error) {
	values := secrets.RcloneConfigValues(o.RcloneConfig)
	defer func() { err = secrets.RedactError(err, values...) }()
	if o.Out != nil {
		r := secrets.NewRedactor(o.Out, values...)
		defer r.Flush()
		o.Out = r
	}

	if err := o.validate(); err != nil {
		return nil, err
	}
	t, err := newTarget(o.App, o.Destination, o.project(), o.Target, o.Password, o.TargetEnv)
	if err != nil {
		return nil, err
	}
	now := time.Now
	if o.Now != nil {
		now = o.Now
	}
	start := now()
	if o.Lock != nil {
		unlock, err := o.Lock(ctx)
		if err != nil {
			return nil, fmt.Errorf("lock: %w", err)
		}
		defer func() {
			uctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
			defer cancel()
			if uerr := unlock(uctx); uerr != nil && err == nil {
				err = fmt.Errorf("unlock: %w", uerr)
			}
		}()
	}

	if err := t.prepareRclone(ctx, o.Host, o.RcloneConfig, start); err != nil {
		return nil, err
	}

	reportLeftovers(ctx, o.Host, o.App, o.Destination, "", o.Leftovers, o.logf)
	ts := start.UTC().Format(tsLayout)
	spool := release.BackupDir(o.App, o.Destination)
	name, token, err := newStagingName("run")
	if err != nil {
		return nil, err
	}
	base := path.Join(spool, name)
	defer func() {
		cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
		defer cancel()
		if cerr := removePrivateStaging(cctx, o.Host, base, token); cerr != nil {
			err = errors.Join(err, &retryUnsafeError{fmt.Errorf("remove private Backup staging %s: %w", base, cerr)})
		}
	}()
	if err := createPrivateStaging(ctx, o.Host, spool, base, token); err != nil {
		return nil, fmt.Errorf("create staging dir: %w", err)
	}
	staging := path.Join(base, ts)
	if err := run(ctx, o.Host, remote.Cmd{Script: safeDir(base, true, false) + "mkdir -m 0700 " + remote.Quote(staging)}); err != nil {
		return nil, fmt.Errorf("create Backup data dir: %w", err)
	}

	m := Manifest{
		App: o.App, Destination: o.Destination, Project: o.project(), Server: o.Host.Name(),
		Version: currentVersion(ctx, o.Host, o.App, o.Destination), CreatedAt: start.UTC(),
		YohoVersion: o.YohoVersion, Services: map[string]ManifestService{},
	}
	var deployed *deployedVolumes
	for _, sb := range o.Services {
		if len(sb.Volumes) > 0 {
			var err error
			deployed, err = readDeployedVolumes(ctx, o.Host, o.App, o.Destination)
			if err != nil {
				return nil, fmt.Errorf("read deployed compose volumes: %w", err)
			}
			break
		}
	}
	for _, svc := range sortedKeys(o.Services) {
		o.logf("backing up %s", svc)
		ms, err := backupService(ctx, o, staging, svc, o.Services[svc], deployed)
		if err != nil {
			return nil, fmt.Errorf("service %s: %w", svc, err)
		}
		m.Services[svc] = ms
	}
	names, err := ListGenerated(ctx, o.Host, o.App, o.Destination)
	if err != nil {
		return nil, fmt.Errorf("list generated secrets: %w", err)
	}
	if len(names) > 0 {
		if t.encryptsAtRest() {
			if err := stageGenerated(ctx, o.Host, o.App, o.Destination, staging, names); err != nil {
				return nil, err
			}
			m.GeneratedSecrets = names
		} else {
			o.logf("generated secrets not included: target %s is not encrypted; set a password or use restic", o.targetLabel())
		}
	}
	mj, _ := json.MarshalIndent(m, "", "  ")
	if err := o.Host.WriteFile(ctx, path.Join(staging, "manifest.json"), mj, 0o600, false); err != nil {
		return nil, fmt.Errorf("write manifest: %w", err)
	}

	o.logf("storing in %s target", t.method())
	res, err = t.store(ctx, o.Host, spool, base, ts)
	if err != nil {
		// Storage may have committed before its reply was lost. Retrying can
		// duplicate a Backup or retention side effects; preserve a known ID.
		return res, &retryUnsafeError{err}
	}
	res.Duration = now().Sub(start)
	o.logf("Backup %s stored (%d bytes, %s)", res.ID, res.Size, res.Duration.Round(time.Second))
	return res, nil
}

func (o *RunOptions) project() string {
	if o.Project != "" {
		return o.Project
	}
	return release.ProjectName(o.App, o.Destination)
}

func (o *RunOptions) logf(format string, a ...any) {
	if o.Out != nil {
		fmt.Fprintf(o.Out, format+"\n", a...)
	}
}

func (o *RunOptions) validate() error {
	if o.Host == nil {
		return errors.New("backup: Host is required")
	}
	if !nameRe.MatchString(o.App) || !nameRe.MatchString(o.Destination) {
		return errors.New("backup: invalid App or Destination name")
	}
	if len(o.Services) == 0 {
		return errors.New("backup: no Services with x-yoho.backup selected")
	}
	if _, err := normalizeRuntime(o.Runtime); err != nil {
		return err
	}
	for svc, sb := range o.Services {
		if !nameRe.MatchString(svc) {
			return fmt.Errorf("backup: invalid Service name %q", svc)
		}
		if len(sb.Volumes) == 0 && len(sb.Dump) == 0 {
			return fmt.Errorf("backup: Service %s has neither volumes nor dump", svc)
		}
		for _, v := range sb.Volumes {
			if !nameRe.MatchString(v) {
				return fmt.Errorf("backup: invalid volume name %q", v)
			}
		}
	}
	return nil
}

// backupService dumps, quiesces and copies the volumes of one Service.
func backupService(ctx context.Context, o RunOptions, staging, svc string, sb config.ServiceBackup, deployed *deployedVolumes) (ManifestService, error) {
	ms := ManifestService{Quiesce: "none"}
	rt, err := normalizeRuntime(o.Runtime)
	if err != nil {
		return ms, err
	}
	if err := checkProjectOwnership(ctx, o.Host, o.project(), o.App, o.Destination, rt); err != nil {
		return ms, err
	}
	cid, err := containerID(ctx, o.Host, o.project(), svc, rt)
	if err != nil {
		return ms, err
	}
	if len(sb.Dump) > 0 {
		ms.Dump = svc + ".dump"
		script := "set -eu; umask 077; docker exec " + remote.Quote(cid) + " " + remote.QuoteArgs(sb.Dump...) +
			" > " + remote.Quote(path.Join(staging, ms.Dump))
		if err := run(ctx, o.Host, remote.Cmd{Script: script}); err != nil {
			return ms, fmt.Errorf("dump: %w", err)
		}
	}
	if len(sb.Volumes) == 0 {
		return ms, nil
	}
	vols := map[string]string{} // compose key -> Docker volume name
	for _, v := range sb.Volumes {
		name, err := deployed.volumeName(ctx, o.Host, o.project(), svc, v, rt)
		if err != nil {
			return ms, err
		}
		vols[v] = name
	}
	if err := checkVolumesMounted(ctx, o.Host, cid, svc, vols); err != nil {
		return ms, err
	}
	ms.Volumes = map[string]string{}
	err = withQuiesced(ctx, o, cid, vols, sb.PreBackup, &ms, func() error {
		for _, v := range sb.Volumes {
			file := svc + "-" + v + ".tar.gz"
			script := "set -eu; docker run --rm --network none -v " + remote.Quote(vols[v]+":/data:ro") +
				" -v " + remote.Quote(staging+":/out") + " " + remote.Quote(HelperImage) +
				" sh -c " + remote.Quote(`umask 077; tar -C /data -czf "/out/$1" . && chown "$2:$3" "/out/$1"`) +
				// The helper runs as root; hand the archive (still 0600) to the
				// deploy user so native restic, which runs as that user, can read it.
				" sh " + remote.Quote(file) + ` "$(id -u)" "$(id -g)"`
			if err := run(ctx, o.Host, remote.Cmd{Script: script}); err != nil {
				return fmt.Errorf("copy volume %s: %w", v, err)
			}
			ms.Volumes[v] = file
		}
		return nil
	})
	return ms, err
}

// withQuiesced runs fn after the pre-backup command, or with every container
// that mounts one of vols paused (not only the Service's own: a second
// container writing to the same named volume would make the copy
// inconsistent). Unpause always runs, with its own deadline, even if ctx is
// done.
func withQuiesced(ctx context.Context, o RunOptions, cid string, vols map[string]string, preBackup []string, ms *ManifestService, fn func() error) (err error) {
	if len(preBackup) > 0 {
		ms.Quiesce = "pre_backup"
		if err := run(ctx, o.Host, remote.Cmd{Script: "set -eu; docker exec " + remote.Quote(cid) + " " + remote.QuoteArgs(preBackup...)}); err != nil {
			return fmt.Errorf("pre-backup: %w", err)
		}
		return fn()
	}
	ms.Quiesce = "pause"
	cids := []string{cid}
	for _, key := range sortedKeys(vols) {
		out, err := o.Host.Output(ctx, remote.Cmd{Script: "docker ps -q --filter " + remote.Quote("volume="+vols[key])})
		if err != nil {
			return fmt.Errorf("find containers using volume %s: %w", key, err)
		}
		cids = appendUniqueIDs(cids, strings.Fields(out))
	}
	// Only touch what Yoho owns and what this Backup stops: refuse when a
	// container of another project mounts the volume, and leave containers
	// that are not running or were already paused alone.
	project := o.project()
	var toPause []string
	for _, id := range cids {
		out, err := o.Host.Output(ctx, remote.Cmd{Script: "docker inspect -f " +
			remote.Quote(`{{index .Config.Labels "com.docker.compose.project"}}|{{index .Config.Labels "com.docker.stack.namespace"}}|{{index .Config.Labels "yoho.app"}}|{{index .Config.Labels "yoho.destination"}}|{{.State.Running}}|{{.State.Paused}}`) +
			" " + remote.Quote(id)})
		if err != nil {
			return fmt.Errorf("inspect container %s: %w", id, err)
		}
		f := strings.Split(strings.TrimSpace(out), "|")
		if len(f) != 6 {
			return fmt.Errorf("inspect container %s: unexpected output %q", id, strings.TrimSpace(out))
		}
		if f[0] != project && f[1] != project {
			return fmt.Errorf("container %s outside project %s mounts the backed-up volume; Yoho will not pause it. Stop it or define backup.pre_backup for the Service", id, project)
		}
		if own := (owner{f[2], f[3]}); own.foreign(o.App, o.Destination) {
			return fmt.Errorf("container %s mounting the backed-up volume belongs to %s, not App %s Destination %s; Yoho will not pause it", id, own, o.App, o.Destination)
		}
		if f[4] == "true" && f[5] != "true" {
			toPause = append(toPause, id)
		}
	}
	var paused []string
	defer func() {
		uctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), unpauseTimeout)
		defer cancel()
		// Unpause what this Backup paused, unconditionally: a cancelled
		// pause may still have applied.
		for _, id := range paused {
			script := "docker unpause " + remote.Quote(id) + " >/dev/null 2>&1 || true; " +
				"test \"$(docker inspect -f '{{.State.Paused}}' " + remote.Quote(id) + ")\" = false"
			if uerr := run(uctx, o.Host, remote.Cmd{Script: script}); uerr != nil {
				err = errors.Join(err, &retryUnsafeError{fmt.Errorf("unpause %s FAILED, container may still be paused: %w", id, uerr)})
			}
		}
	}()
	for _, id := range toPause {
		paused = append(paused, id)
		if err := run(ctx, o.Host, remote.Cmd{Script: "set -eu; docker pause " + remote.Quote(id) + " >/dev/null"}); err != nil {
			return fmt.Errorf("pause %s: %w", id, err)
		}
	}
	return fn()
}

// owner is the yoho.app and yoho.destination labels of one container.
type owner struct{ app, dest string }

func (o owner) String() string { return "App " + o.app + " Destination " + o.dest }

// foreign reports whether o is labeled for another App Destination.
// Containers without the labels (older Yoho versions) are not foreign.
func (o owner) foreign(app, dest string) bool {
	return o.app != "" && (o.app != app || o.dest != dest)
}

// checkProjectOwnership refuses to work in a compose project or stack
// namespace whose containers are labeled for another App Destination.
// Project names join App and Destination with '-', so App foo-bar /
// Destination prod and App foo / Destination bar-prod share a project.
func checkProjectOwnership(ctx context.Context, h remote.Host, project, app, dest, runtime string) error {
	label := "com.docker.compose.project"
	if runtime == "swarm" {
		label = "com.docker.stack.namespace"
	}
	out, err := h.Output(ctx, remote.Cmd{Script: "docker ps -a --filter " + remote.Quote("label="+label+"="+project) +
		` --format '{{.Label "yoho.app"}}|{{.Label "yoho.destination"}}'`})
	if err != nil {
		return fmt.Errorf("list project containers: %w", err)
	}
	for _, l := range strings.Split(out, "\n") {
		a, d, _ := strings.Cut(strings.TrimSpace(l), "|")
		if o := (owner{a, d}); o.foreign(app, dest) {
			return fmt.Errorf("project %s runs containers of %s; App %s Destination %s will not back up or restore them. Rename the App or Destination", project, o, app, dest)
		}
	}
	return nil
}

// checkVolumesMounted refuses a volume the Service's container does not
// mount: a volume found by project name alone may belong to another App.
func checkVolumesMounted(ctx context.Context, h remote.Host, cid, svc string, vols map[string]string) error {
	out, err := h.Output(ctx, remote.Cmd{Script: "docker inspect -f " + remote.Quote(`{{range .Mounts}}{{.Name}}{{"\n"}}{{end}}`) + " " + remote.Quote(cid)})
	if err != nil {
		return fmt.Errorf("inspect mounts of %s: %w", cid, err)
	}
	mounted := map[string]bool{}
	for _, n := range strings.Fields(out) {
		mounted[n] = true
	}
	for _, key := range sortedKeys(vols) {
		if !mounted[vols[key]] {
			return fmt.Errorf("volume %s (%s) is not mounted by Service %s; refusing to back up a volume that may belong to another App", key, vols[key], svc)
		}
	}
	return nil
}

func appendUniqueIDs(ids, more []string) []string {
	for _, m := range more {
		dup := false
		for _, id := range ids {
			// ps -q prints 12-char short ids; cid may be a full id.
			if strings.HasPrefix(id, m) || strings.HasPrefix(m, id) {
				dup = true
				break
			}
		}
		if !dup {
			ids = append(ids, m)
		}
	}
	return ids
}

func normalizeRuntime(runtime string) (string, error) {
	switch runtime {
	case "", "compose":
		return "compose", nil
	case "swarm":
		return "swarm", nil
	default:
		return "", fmt.Errorf("backup: unknown runtime %q", runtime)
	}
}

func containerID(ctx context.Context, h remote.Host, project, svc, runtime string) (string, error) {
	var script string
	if runtime == "swarm" {
		// First running task of the Service on this node. Stateful Services
		// are pinned to the host the CLI is connected to.
		script = "docker ps -q --filter " + remote.Quote("label=com.docker.swarm.service.name="+project+"_"+svc) + " --filter status=running"
	} else {
		script = "docker compose -p " + remote.Quote(project) + " ps -q " + remote.Quote(svc)
	}
	out, err := h.Output(ctx, remote.Cmd{Script: script})
	if err != nil {
		return "", fmt.Errorf("find container: %w", err)
	}
	id, _, _ := strings.Cut(strings.TrimSpace(out), "\n")
	if id == "" {
		return "", fmt.Errorf("no running container for Service %s in project %s", svc, project)
	}
	return strings.TrimSpace(id), nil
}

// parseExternalVolumes extracts external volume key -> Docker volume name
// mappings from a compiled compose file. Non-external volumes are omitted so
// they continue to resolve via Compose/Swarm labels.
func parseExternalVolumes(compiled []byte) (map[string]string, error) {
	var doc struct {
		Volumes map[string]any `yaml:"volumes"`
	}
	if err := yaml.Unmarshal(compiled, &doc); err != nil {
		return nil, fmt.Errorf("parse deployed compose volumes: %w", err)
	}
	var out map[string]string
	for key, raw := range doc.Volumes {
		m, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		var name string
		isExt := false
		switch v := m["external"].(type) {
		case bool:
			if v {
				isExt = true
				name, _ = m["name"].(string)
			}
		case map[string]any:
			isExt = true
			name, _ = v["name"].(string)
			if name == "" {
				name, _ = m["name"].(string)
			}
		}
		if !isExt {
			continue
		}
		if name == "" {
			name = key
		}
		if !nameRe.MatchString(name) {
			return nil, fmt.Errorf("external volume %s has invalid Docker volume name %q", key, name)
		}
		if out == nil {
			out = map[string]string{}
		}
		out[key] = name
	}
	return out, nil
}

// serviceVolumeMounts returns, per Service, the named volume keys it mounts
// in a compiled compose file (long syntax `type: volume` or short `key:/path`).
// Bind mounts and anonymous volumes are omitted.
func serviceVolumeMounts(compiled []byte) (map[string]map[string]bool, error) {
	var doc struct {
		Services map[string]struct {
			Volumes []any `yaml:"volumes"`
		} `yaml:"services"`
	}
	if err := yaml.Unmarshal(compiled, &doc); err != nil {
		return nil, fmt.Errorf("parse deployed compose services: %w", err)
	}
	out := map[string]map[string]bool{}
	for svc, s := range doc.Services {
		for _, raw := range s.Volumes {
			var src string
			switch v := raw.(type) {
			case string:
				parts := strings.SplitN(v, ":", 2)
				if len(parts) < 2 {
					continue // anonymous volume
				}
				src = parts[0]
				if strings.HasPrefix(src, "/") || strings.HasPrefix(src, ".") || strings.HasPrefix(src, "~") || strings.HasPrefix(src, "$") {
					continue // bind mount
				}
			case map[string]any:
				if t, _ := v["type"].(string); t != "" && t != "volume" {
					continue
				}
				src, _ = v["source"].(string)
			}
			if src == "" {
				continue
			}
			if out[svc] == nil {
				out[svc] = map[string]bool{}
			}
			out[svc][src] = true
		}
	}
	return out, nil
}

// deployedVolumes is what the deployed Release's compose file says about
// volumes. A nil *deployedVolumes means there is no deployed compose file:
// every volume resolves through Compose/Swarm labels, as before external
// volume support.
type deployedVolumes struct {
	external map[string]string          // volume key -> Docker volume name
	mounts   map[string]map[string]bool // Service -> volume keys it mounts
	// unread is set when current/compose.yaml exists but failed the path
	// safety check or did not parse. It is not trusted; it only becomes fatal
	// when a volume cannot be found by labels (it may be external).
	unread error
}

// parseDeployedVolumes reads external volumes and Service mounts from a
// compiled compose file.
func parseDeployedVolumes(compiled []byte) (*deployedVolumes, error) {
	ext, err := parseExternalVolumes(compiled)
	if err != nil {
		return nil, err
	}
	mounts, err := serviceVolumeMounts(compiled)
	if err != nil {
		return nil, err
	}
	return &deployedVolumes{external: ext, mounts: mounts}, nil
}

// readDeployedVolumes reads the Server's verified current/compose.yaml.
// Returns nil (label lookup only) when no compose file exists yet, and a
// value carrying unread when the file exists but is unsafe, unreadable or
// unparsable.
func readDeployedVolumes(ctx context.Context, h remote.Host, app, dest string) (*deployedVolumes, error) {
	appDir := release.AppDir(app, dest)
	current := path.Join(appDir, "current")
	// "missing" only when every existing directory on the way is searchable,
	// so a permission problem (EACCES) is never mistaken for "not deployed".
	out, err := h.Output(ctx, remote.Cmd{Script: "set -eu\nc=" + remote.Quote(current) + "\n" +
		"if [ -e \"$c\" ] || [ -L \"$c\" ]; then echo present; exit 0; fi\n" +
		"d=${c%/*}\nwhile [ -n \"$d\" ]; do\n" +
		"  if [ -e \"$d\" ]; then [ -x \"$d\" ] || { echo \"inaccessible $d\"; exit 0; }; fi\n" +
		"  d=${d%/*}\ndone\necho missing\n"})
	if err != nil {
		return nil, err
	}
	switch f := strings.Fields(out); {
	case len(f) == 1 && f[0] == "present":
	case len(f) == 1 && f[0] == "missing":
		return nil, nil
	case len(f) >= 2 && f[0] == "inaccessible":
		return &deployedVolumes{unread: fmt.Errorf("cannot check %s: %s is not searchable by the SSH user", current, f[1])}, nil
	default:
		return &deployedVolumes{unread: fmt.Errorf("cannot check %s: unexpected output %q", current, strings.TrimSpace(out))}, nil
	}
	if err := h.Run(ctx, remote.Cmd{Script: appLink(app, dest) + safeCurrentFile(appDir, "compose.yaml")}); err != nil {
		return &deployedVolumes{unread: err}, nil
	}
	b, err := h.ReadFile(ctx, path.Join(current, "compose.yaml"), false)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		// Present but unreadable (for example root-owned 0600): like an
		// unsafe file, never trusted, only reported if labels find nothing.
		return &deployedVolumes{unread: fmt.Errorf("read %s: %w", path.Join(current, "compose.yaml"), err)}, nil
	}
	d, err := parseDeployedVolumes(b)
	if err != nil {
		return &deployedVolumes{unread: err}, nil
	}
	return d, nil
}

// volumeName resolves the volume key that Service svc backs up or restores.
// An external volume is used only when the deployed Service mounts it: a
// declared but detached external volume may hold data nothing uses any more,
// and a restore would wipe it.
func (d *deployedVolumes) volumeName(ctx context.Context, h remote.Host, project, svc, key, runtime string) (string, error) {
	if d != nil {
		if ext, ok := d.external[key]; ok {
			if runtime == "swarm" {
				// A Swarm spec only proves a volume name; node-local volumes of
				// that name can exist on several nodes. Fail closed.
				return "", fmt.Errorf("external volume %s (%s) of Service %s: external volumes are not supported for Swarm Backups and restores (node-local copies cannot be told apart); back it up from the node that owns it, or use a stack-managed volume", key, ext, svc)
			}
			if !d.mounts[svc][key] {
				return "", fmt.Errorf("external volume %s (%s) is not mounted by Service %s in the deployed Release; refusing to use it", key, ext, svc)
			}
			name, err := volumeName(ctx, h, project, key, runtime, map[string]string{key: ext})
			if err != nil {
				return "", err
			}
			// current/ can lag the runtime: a failed deploy may have replaced
			// the Service without the mount. Only the live runtime proves use.
			if err := liveServiceMounts(ctx, h, project, svc, name); err != nil {
				return "", fmt.Errorf("external volume %s (%s): %w", key, name, err)
			}
			return name, nil
		}
	}
	name, err := volumeName(ctx, h, project, key, runtime, nil)
	if err != nil && d != nil && d.unread != nil {
		return "", fmt.Errorf("%w; the deployed compose file could not be checked for external volumes: %w", err, d.unread)
	}
	return name, err
}

// liveServiceMounts proves from the runtime that Compose Service svc of
// project mounts Docker volume name: it needs at least one regular container
// and every regular container (running or stopped) must mount it. `docker
// compose run` one-offs (com.docker.compose.oneoff=True) prove nothing.
func liveServiceMounts(ctx context.Context, h remote.Host, project, svc, name string) error {
	script := "set -eu\nwant=" + remote.Quote(name) + "\n" +
		"ids=$(docker ps -aq --no-trunc --filter " + remote.Quote("label=com.docker.compose.project="+project) + " --filter " + remote.Quote("label=com.docker.compose.service="+svc) + " --filter " + remote.Quote("label=com.docker.compose.oneoff=False") + ")\n" +
		"[ -n \"$ids\" ] || { echo none; exit 0; }\n" +
		"for c in $ids; do\n" +
		"  m=$(docker inspect -f '{{range .Mounts}}{{if eq .Type \"volume\"}}{{.Name}} {{end}}{{end}}' \"$c\")\n" +
		"  case \" $m \" in *\" $want \"*) ;; *) echo \"missing $c\"; exit 0;; esac\n" +
		"done\necho ok\n"
	out, err := h.Output(ctx, remote.Cmd{Script: script})
	if err != nil {
		return fmt.Errorf("check which containers of Service %s mount it: %w", svc, err)
	}
	switch f := strings.Fields(out); {
	case len(f) == 1 && f[0] == "ok":
		return nil
	case len(f) >= 1 && f[0] == "none":
		return fmt.Errorf("Service %s has no deployed container (one-off `run` containers do not count) to prove it uses this volume; refusing (deploy the App first)", svc)
	case len(f) >= 2 && f[0] == "missing":
		return fmt.Errorf("Service %s (%s) does not mount it on the Server, though the deployed Release does; a failed deploy may have replaced it; refusing (deploy again first)", svc, f[1])
	default:
		return fmt.Errorf("check which containers of Service %s mount it: unexpected output %q", svc, strings.TrimSpace(out))
	}
}

// volumeName resolves a compose volume key to the Docker volume name.
// External volumes (declared in the deployed compose file) are verified by
// exact name via `docker volume inspect`. Managed Compose volumes use compose
// labels (custom `name:` is honored). Swarm stack volumes are named
// <project>_<key> and labelled with the stack namespace.
func volumeName(ctx context.Context, h remote.Host, project, vol, runtime string, extVols map[string]string) (string, error) {
	if ext, ok := extVols[vol]; ok {
		if !nameRe.MatchString(ext) {
			return "", fmt.Errorf("external volume %s has invalid Docker volume name %q", vol, ext)
		}
		out, err := h.Output(ctx, remote.Cmd{Script: "docker volume inspect -f '{{.Name}}' " + remote.Quote(ext)})
		if err != nil {
			return "", fmt.Errorf("external volume %s (%s) of project %s: %w", vol, ext, project, err)
		}
		got := strings.TrimSpace(out)
		if got != ext {
			return "", fmt.Errorf("external volume %s (%s) of project %s: found %q, want %q", vol, ext, project, got, ext)
		}
		return ext, nil
	}
	if runtime == "swarm" {
		out, err := h.Output(ctx, remote.Cmd{Script: "docker volume ls -q --filter " + remote.Quote("label=com.docker.stack.namespace="+project)})
		if err != nil {
			return "", fmt.Errorf("resolve volume %s: %w", vol, err)
		}
		want := project + "_" + vol
		var match []string
		for _, n := range strings.Fields(out) {
			if n == want {
				match = append(match, n)
			}
		}
		if len(match) != 1 {
			return "", fmt.Errorf("volume %s of project %s: found %d Docker volumes named %s, want 1", vol, project, len(match), want)
		}
		return match[0], nil
	}
	out, err := h.Output(ctx, remote.Cmd{Script: "docker volume ls -q --filter " +
		remote.Quote("label=com.docker.compose.project="+project) + " --filter " +
		remote.Quote("label=com.docker.compose.volume="+vol)})
	if err != nil {
		return "", fmt.Errorf("resolve volume %s: %w", vol, err)
	}
	names := strings.Fields(out)
	if len(names) != 1 {
		return "", fmt.Errorf("volume %s of project %s: found %d Docker volumes, want 1", vol, project, len(names))
	}
	return names[0], nil
}

// currentVersion reads the current Release version; empty when unknown.
func currentVersion(ctx context.Context, h remote.Host, app, dest string) string {
	if err := h.Run(ctx, remote.Cmd{Script: appLink(app, dest) + safeCurrentFile(release.AppDir(app, dest), "release.json")}); err != nil {
		return ""
	}
	b, err := h.ReadFile(ctx, path.Join(release.AppDir(app, dest), "current", "release.json"), false)
	if err != nil {
		return ""
	}
	var r release.Release
	if json.Unmarshal(b, &r) != nil {
		return ""
	}
	return r.Version
}

func run(ctx context.Context, h remote.Host, c remote.Cmd) error {
	return h.Run(ctx, c)
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func parseInt(s string) int64 {
	n, _ := strconv.ParseInt(strings.TrimSpace(s), 10, 64)
	return n
}
