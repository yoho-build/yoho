// Package build builds an App's Service images on the Builder.
//
// Builder locations:
//   - local (default): `docker buildx build --load` on this machine.
//   - remote: a buildx docker-container builder created on the build Server
//     with `docker buildx create ssh://<remote>`; the image is built there and
//     `--load` streams the result back into the local daemon, so the normal
//     image transport ships it to Servers afterwards. With Options.Direct
//     (builder.direct, see UseDirect) the build instead runs on the remote
//     Docker's own BuildKit through a docker context, the image stays in
//     that Docker, and ShipDirect streams it to the Servers.
//   - server: the build inputs are rsynced to the Destination's Server and
//     built there with `docker build`, so no transport is needed. Build
//     secrets travel as env through remote.Cmd.Env. See source.go and
//     ADR 0009 for what ships.
package build

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"

	"github.com/compose-spec/compose-go/v2/types"

	"github.com/yoho-build/yoho/internal/config"
	"github.com/yoho-build/yoho/internal/release"
	"github.com/yoho-build/yoho/internal/remote"
	"github.com/yoho-build/yoho/internal/safepath"
)

// Command is a local process invocation.
type Command struct {
	Argv []string
	// Extra KEY=value entries appended to os.Environ().
	Env    []string
	Stdin  io.Reader
	Stdout io.Writer
	Stderr io.Writer
}

// Exec runs a local command. Errors with ExitCode() report non-zero exits.
type Exec func(ctx context.Context, c Command) error

// Options configures Images.
type Options struct {
	Refresh bool // Pull base images and build without layer cache.
	// Dir is the directory of the Yoho file; relative build contexts resolve
	// against Project.WorkingDir, falling back to Dir.
	Dir string
	// ExcludeFrom is a NUL-separated rsync exclude file (everything under
	// the transfer root that does not ship) for location=server; set by
	// syncSource.
	ExcludeFrom string
	App         string
	Destination string // location=server: picks <AppDir>/source
	Version     string
	Project     *types.Project
	Builder     config.Builder
	Registry    *config.Registry
	// Direct (location=remote): build into the remote Builder's Docker
	// without --load, for ShipDirect. Decided by UseDirect.
	Direct bool
	// Target platforms (e.g. linux/amd64). Default Builder.Platforms; when
	// both are empty buildx builds for its native platform.
	Platforms []string
	// KEY=value build secrets, set as env on the docker process (never argv).
	BuildEnv []string
	// Extra raw arguments for every build, e.g. ["--secret", "id=X,env=X"].
	BuildSecretArgs []string
	Out             io.Writer
	// Host is the Destination's Server (location=server).
	Host remote.Host
	// RsyncTarget overrides the rsync destination [user@]host[:port] for
	// location=server. Default: derived from Host when it is *remote.SSH;
	// a *remote.Local Host syncs to a local path.
	RsyncTarget string
	// SourceDir overrides the Server source directory for location=server.
	SourceDir string
	// OnSource, when set, receives what a location=server build ships,
	// before the transfer.
	OnSource func(SourceSummary)
	// OnBuild, when set, is called before each Service build with the
	// Service name and its 1-based position i of n.
	OnBuild func(service string, i, n int)
	// OnBuilt, when set, is called after each Service build with its error
	// (nil on success) and how long it took.
	OnBuilt func(service string, err error, d time.Duration)
	// Progress, when set, makes local/remote buildx builds run with
	// --progress=rawjson and reports step progress; the text log still goes
	// to Out. Nil keeps buildx's own output (verbose mode).
	Progress func(BuildProgress)
	// index and total of the Service being built (for Progress).
	index, total int
	// cacheDir is the shared seed copy of the source (location=server); the
	// build itself runs in the private SourceDir, inside runDir.
	cacheDir string
	// runDir is this invocation's private (0700) directory holding SourceDir.
	runDir string
	// root is the local transfer root (location=server).
	root string
	// Exec runs local commands. Default os/exec.
	Exec Exec
	// GOOS, GOARCH and LookPath feed ResolveEngine. Default: this machine
	// and exec.LookPath.
	GOOS, GOARCH string
	LookPath     func(string) (string, error)
	// AttemptToken, when set for local builds, builds into a bounded
	// attempt-scoped local tag (<repo>:yoho-try-<hash12>-<token8>) so
	// concurrent CI jobs sharing a Docker socket never overwrite each other's
	// local image tags. Image.AttemptRef carries that tag; Image.Ref stays the
	// final Server reference.
	AttemptToken string
}

// SourceSummary is what a location=server build ships: the local transfer
// root and the files under it, counted by Yoho's own walk.
type SourceSummary struct {
	Root  string
	Files int
	Bytes int64
}

// Image is the image a Service runs.
type Image struct {
	Ref string // name:tag
	// ID is the local (or Server, for location=server) image ID when built.
	ID string
	// Built is true for Services with a build section.
	Built bool
	// Engine that built the image (docker or container). container images
	// live in Apple container's store, not Docker's; transport must export
	// them with `container image save`.
	Engine string
	// AttemptRef is the local attempt-scoped tag built when Options.AttemptToken
	// is set (empty otherwise, meaning the local tag equals Ref).
	AttemptRef string
}

// AttemptImageRef derives a bounded temporary Docker tag (<= 34 chars) from
// ref and token so even 128-character Versions stay within Docker's tag limit.
func AttemptImageRef(ref, token string) string {
	slash := strings.LastIndex(ref, "/")
	repo, tag := ref, "latest"
	if colon := strings.LastIndex(ref, ":"); colon > slash {
		repo, tag = ref[:colon], ref[colon+1:]
	}
	sum := sha256.Sum256([]byte(tag))
	h := hex.EncodeToString(sum[:6])
	if len(token) > 8 {
		token = token[:8]
	}
	if token == "" {
		return repo + ":yoho-try-" + h
	}
	return repo + ":yoho-try-" + h + "-" + token
}

// ImageName is <prefix>/<app>-<destination>-<service>:<version>, lowercase.
// Prefix is registry.prefix, else registry.server, else "yoho". The
// Destination is part of the name because one Version built for two
// Destinations that share a Server must not share (and retag) one image.
func ImageName(reg *config.Registry, app, destination, service, version string) string {
	prefix := "yoho"
	if reg != nil {
		if reg.Prefix != "" {
			prefix = strings.TrimSuffix(reg.Prefix, "/")
		} else if reg.Server != "" {
			prefix = strings.TrimSuffix(reg.Server, "/")
		}
	}
	name := app
	if destination != "" {
		name += "-" + destination
	}
	return strings.ToLower(prefix + "/" + name + "-" + service + ":" + version)
}

// Images builds every Service with a build section and returns Service ->
// Image for all Services (unbuilt Services keep their compose image).
func Images(ctx context.Context, o Options) (_ map[string]Image, err error) {
	if o.Project == nil {
		return nil, errors.New("build: no compose project")
	}
	if o.Exec == nil {
		o.Exec = osExec
	}
	if o.Out == nil {
		o.Out = io.Discard
	}
	if len(o.Platforms) == 0 {
		o.Platforms = o.Builder.Platforms
	}
	if o.Dir == "" {
		o.Dir = o.Project.WorkingDir
	}
	res := map[string]Image{}
	var names []string
	for name, svc := range o.Project.Services {
		if svc.Build == nil {
			res[name] = Image{Ref: svc.Image}
			continue
		}
		names = append(names, name)
	}
	sort.Strings(names)
	if len(names) == 0 {
		return res, nil
	}

	loc := o.Builder.Location
	if loc == "" {
		loc = "local"
	}
	var builder string
	engine := EngineDocker
	switch loc {
	case "local":
		var reason string
		engine, reason = o.resolveEngine(ctx)
		if engine == EngineContainer {
			for _, name := range names {
				if u := containerUnsupported(o.Project.Services[name].Build); len(u) > 0 {
					if o.Builder.Engine == EngineContainer {
						return nil, fmt.Errorf("build %s: container engine does not support %s; set builder.engine: docker", name, strings.Join(u, ", "))
					}
					engine, reason = EngineDocker, fmt.Sprintf("service %s uses %s, which container build lacks", name, strings.Join(u, ", "))
					break
				}
			}
		}
		fmt.Fprintf(o.Out, "Build engine: %s (%s)\n", engine, reason)
		if engine == EngineContainer {
			noteContainerUpdate(ctx, o.Exec)
		}
	case "remote":
		if o.Builder.Remote == "" {
			return nil, errors.New("builder.location=remote needs builder.remote")
		}
		ensure := ensureRemoteBuilder
		if o.Direct {
			ensure = ensureDirectContext
		}
		b, err := ensure(ctx, o)
		if err != nil {
			return nil, err
		}
		builder = b
	case "server":
		if o.Host == nil {
			return nil, errors.New("builder.location=server needs a Server")
		}
		plan, err := planSource(o, names)
		if err != nil {
			return nil, err
		}
		o.root = plan.root
		if o.OnSource != nil {
			o.OnSource(SourceSummary{Root: plan.root, Files: plan.files, Bytes: plan.bytes})
		}
		// A private source dir per invocation: deploys of the same Destination
		// can overlap (the Destination lock is only taken after the build), and
		// a shared dir would let one rsync --delete change what the other builds.
		o.cacheDir = o.sourceDir()
		o.runDir = o.cacheDir + ".run-" + newRunID()
		o.SourceDir = path.Join(o.runDir, "source")
		done := false
		defer func() { finishSource(o, done) }()
		if err := syncSource(ctx, o, plan); err != nil {
			return nil, err
		}
		defer func() { done = err == nil }()
	default:
		return nil, fmt.Errorf("unknown builder.location %q", loc)
	}

	for i, name := range names {
		if o.OnBuild != nil {
			o.OnBuild(name, i+1, len(names))
		}
		o.index, o.total = i+1, len(names)
		started := time.Now()
		svc := o.Project.Services[name]
		ref := ImageName(o.Registry, o.App, o.Destination, name, o.Version)
		buildRef := ref
		attemptRef := ""
		if loc == "local" && o.AttemptToken != "" {
			buildRef = AttemptImageRef(ref, o.AttemptToken)
			attemptRef = buildRef
		}
		fmt.Fprintf(o.Out, "Building %s (%s) on %s builder\n", name, ref, loc)
		var id string
		var err error
		switch {
		case loc == "server":
			id, err = buildOnServer(ctx, o, name, svc, ref)
		case engine == EngineContainer:
			id, err = buildContainer(ctx, o, name, svc, buildRef)
		default:
			id, err = buildLocal(ctx, o, name, svc, buildRef, builder)
		}
		if o.OnBuilt != nil {
			o.OnBuilt(name, err, time.Since(started))
		}
		if err != nil {
			return nil, fmt.Errorf("build %s: %w", name, err)
		}
		res[name] = Image{Ref: ref, ID: id, Built: true, Engine: engine, AttemptRef: attemptRef}
	}
	return res, nil
}

func (o Options) resolveEngine(ctx context.Context) (string, string) {
	goos, goarch := o.GOOS, o.GOARCH
	if goos == "" {
		goos = runtime.GOOS
	}
	if goarch == "" {
		goarch = runtime.GOARCH
	}
	lp := o.LookPath
	if lp == nil {
		lp = exec.LookPath
	}
	return ResolveEngine(o.Builder, goos, goarch, lp, func() error { return ContainerStatus(ctx, o.Exec) })
}

// spec is a build resolved to paths on the machine running docker.
type spec struct {
	context    string
	dockerfile string // path, or "-" with inline on stdin
	inline     string
}

func (o Options) baseDir() string {
	if o.Project != nil && o.Project.WorkingDir != "" {
		return o.Project.WorkingDir
	}
	return o.Dir
}

func isRemoteContext(c string) bool {
	return strings.Contains(c, "://") || strings.HasPrefix(c, "git@")
}

func localSpec(o Options, b *types.BuildConfig) spec {
	ctxDir := b.Context
	if ctxDir == "" {
		ctxDir = "."
	}
	if !isRemoteContext(ctxDir) {
		ctxDir = resolveLocal(o, ctxDir)
	}
	s := spec{context: ctxDir}
	switch {
	case b.DockerfileInline != "":
		s.dockerfile, s.inline = "-", b.DockerfileInline
	case b.Dockerfile != "" && (filepath.IsAbs(b.Dockerfile) || isRemoteContext(ctxDir)):
		s.dockerfile = b.Dockerfile
	case b.Dockerfile != "":
		// compose resolves dockerfile against the context; docker -f against cwd.
		s.dockerfile = filepath.Join(ctxDir, b.Dockerfile)
	}
	return s
}

// buildArgs renders docker build flags (after "docker buildx build" or
// "docker build"). mapPath rewrites local paths (additional contexts,
// secrets) for the machine running docker.
func buildArgs(o Options, service string, b *types.BuildConfig, s spec, ref string, mapPath func(string) (string, error)) ([]string, error) {
	a := []string{"--tag", ref}
	if s.dockerfile != "" {
		a = append(a, "--file", s.dockerfile)
	}
	for _, k := range sortedKeys(b.Args) {
		if v := b.Args[k]; v != nil {
			a = append(a, "--build-arg", k+"="+*v)
		} else {
			a = append(a, "--build-arg", k)
		}
	}
	a = append(a, labelArgs(o, service, b)...)
	if b.Target != "" {
		a = append(a, "--target", b.Target)
	}
	if b.Network != "" {
		a = append(a, "--network", b.Network)
	}
	if b.NoCache || o.Refresh {
		a = append(a, "--no-cache")
	}
	if b.Pull || o.Refresh {
		a = append(a, "--pull")
	}
	for _, c := range b.CacheFrom {
		a = append(a, "--cache-from", c)
	}
	for _, c := range b.CacheTo {
		a = append(a, "--cache-to", c)
	}
	for _, k := range sortedKeys(b.AdditionalContexts) {
		v := b.AdditionalContexts[k]
		if isLocalContext(v) {
			p, err := mapPath(resolveLocal(o, v))
			if err != nil {
				return nil, fmt.Errorf("additional context %s: %w", k, err)
			}
			v = p
		}
		a = append(a, "--build-context", k+"="+v)
	}
	for _, k := range b.SSH {
		if k.Path != "" {
			a = append(a, "--ssh", k.ID+"="+k.Path)
		} else {
			a = append(a, "--ssh", k.ID)
		}
	}
	sec, err := secretArgs(o, b, mapPath)
	if err != nil {
		return nil, err
	}
	a = append(a, sec...)
	a = append(a, o.BuildSecretArgs...)
	return append(a, s.context), nil
}

func labelArgs(o Options, service string, b *types.BuildConfig) []string {
	labels := map[string]string{}
	for k, v := range b.Labels {
		labels[k] = v
	}
	labels["yoho.app"] = o.App
	if o.Destination != "" {
		labels["yoho.destination"] = o.Destination
	}
	labels["yoho.service"] = service
	labels["yoho.version"] = o.Version
	var a []string
	for _, k := range sortedKeys(labels) {
		a = append(a, "--label", k+"="+labels[k])
	}
	return a
}

// secretArgs renders --secret flags; values are referenced by env name or
// file path, never inlined.
func secretArgs(o Options, b *types.BuildConfig, mapPath func(string) (string, error)) ([]string, error) {
	var a []string
	seen := map[string]bool{}
	for _, k := range o.Builder.Secrets {
		seen[k] = true
		a = append(a, "--secret", "id="+k+",env="+k)
	}
	for _, sec := range b.Secrets {
		id := sec.Target
		if id == "" {
			id = sec.Source
		}
		if seen[id] {
			continue
		}
		seen[id] = true
		def, ok := o.Project.Secrets[sec.Source]
		switch {
		case !ok:
			return nil, fmt.Errorf("build secret %q is not defined in top-level secrets", sec.Source)
		case def.Environment != "":
			a = append(a, "--secret", "id="+id+",env="+def.Environment)
		case def.File != "":
			p, err := mapPath(resolveLocal(o, def.File))
			if err != nil {
				return nil, fmt.Errorf("build secret %q: %w", sec.Source, err)
			}
			a = append(a, "--secret", "id="+id+",src="+p)
		default:
			return nil, fmt.Errorf("build secret %q: only environment or file secrets are supported", sec.Source)
		}
	}
	return a, nil
}

func buildLocal(ctx context.Context, o Options, service string, svc types.ServiceConfig, ref, builder string) (string, error) {
	s := localSpec(o, svc.Build)
	flags, err := buildArgs(o, service, svc.Build, s, ref, func(p string) (string, error) { return p, nil })
	if err != nil {
		return "", err
	}
	argv := []string{"docker", "buildx", "build", "--load"}
	if o.Direct {
		// buildx accepts a context's docker-driver builder only with that
		// context selected; --builder still overrides an inherited BUILDX_BUILDER.
		argv = []string{"docker", "--context", builder, "buildx", "build"}
	}
	if builder != "" {
		argv = append(argv, "--builder", builder)
	}
	if len(o.Platforms) > 0 {
		argv = append(argv, "--platform", strings.Join(o.Platforms, ","))
	}
	argv = append(argv, flags...)
	run := func(argv []string, stderr io.Writer) error {
		c := Command{Argv: argv, Env: o.BuildEnv, Stdout: o.Out, Stderr: stderr}
		if s.inline != "" {
			c.Stdin = strings.NewReader(s.inline)
		}
		return o.Exec(ctx, c)
	}
	if o.Progress == nil {
		err = run(argv, o.Out)
	} else {
		// --progress goes right after "build" (before the flags).
		at := len(argv) - len(flags)
		pargv := append(append(append([]string(nil), argv[:at]...), "--progress=rawjson"), argv[at:]...)
		pp := newProgressParser(o.Out, func(step string, done, steps, cached int) {
			o.Progress(BuildProgress{Service: service, Index: o.index, Total: o.total, Step: step, Done: done, Steps: steps, Cached: cached})
		})
		err = run(pargv, pp)
		pp.Close()
		if err != nil && pp.rejectedRawJSON() {
			err = run(argv, o.Out) // old buildx: plain output, once
		}
	}
	if err != nil {
		return "", err
	}
	inspect := []string{"docker", "image", "inspect", "--format", "{{.Id}}", ref}
	if o.Direct {
		// The image is in the remote Docker the context points at.
		inspect = append([]string{"docker", "--context", builder}, inspect[1:]...)
	}
	var out bytes.Buffer
	if err := o.Exec(ctx, Command{Argv: inspect, Stdout: &out, Stderr: io.Discard}); err != nil {
		return "", nil // ID is best effort
	}
	return strings.TrimSpace(out.String()), nil
}

// RemoteBuilderName is the buildx builder Yoho creates for a remote target.
func RemoteBuilderName(target string) string {
	sum := sha256.Sum256([]byte(target))
	return "yoho-remote-" + hex.EncodeToString(sum[:4])
}

func ensureRemoteBuilder(ctx context.Context, o Options) (string, error) {
	name := RemoteBuilderName(o.Builder.Remote)
	if err := o.Exec(ctx, Command{Argv: []string{"docker", "buildx", "inspect", name}, Stdout: io.Discard, Stderr: io.Discard}); err == nil {
		return name, nil
	}
	ep := o.Builder.Remote
	if !strings.HasPrefix(ep, "ssh://") {
		ep = "ssh://" + ep
	}
	argv := []string{"docker", "buildx", "create", "--name", name, "--driver", "docker-container", ep}
	if err := o.Exec(ctx, Command{Argv: argv, Stdout: o.Out, Stderr: o.Out}); err != nil {
		return "", fmt.Errorf("create remote builder %s: %w", ep, err)
	}
	return name, nil
}

// DirectContextName is the docker context Yoho creates for a direct remote
// build (builder.direct).
func DirectContextName(target string) string { return RemoteBuilderName(target) + "-d" }

// ensureDirectContext creates a docker context for the remote Builder's
// Docker over ssh. buildx lists every context as a builder with the docker
// driver: it builds with that Docker's BuildKit and stores the image there,
// where ShipDirect finds it. A docker-container builder would keep the image
// inside BuildKit, with nothing for `docker save` on the Builder.
func ensureDirectContext(ctx context.Context, o Options) (string, error) {
	name := DirectContextName(o.Builder.Remote)
	exists := func() bool {
		return o.Exec(ctx, Command{Argv: []string{"docker", "context", "inspect", name}, Stdout: io.Discard, Stderr: io.Discard}) == nil
	}
	if exists() {
		return name, nil
	}
	if _, _, _, err := remote.ParseTarget(o.Builder.Remote); err != nil || strings.Contains(o.Builder.Remote, ",") {
		return "", fmt.Errorf("builder.remote %q is not an ssh target", o.Builder.Remote)
	}
	ep := "ssh://" + strings.TrimPrefix(o.Builder.Remote, "ssh://")
	argv := []string{"docker", "context", "create", name, "--description", "Yoho remote Builder (direct ship)", "--docker", "host=" + ep}
	// A concurrent deploy may have created it first.
	if err := o.Exec(ctx, Command{Argv: argv, Stdout: o.Out, Stderr: o.Out}); err != nil && !exists() {
		return "", fmt.Errorf("create docker context for %s: %w", ep, err)
	}
	return name, nil
}

// SourceDir is where location=server syncs the build source.
func SourceDir(app, destination string) string {
	return path.Join(release.AppDir(app, destination), "source")
}

// newRunID names a private source dir; a variable so tests are deterministic.
var newRunID = func() string {
	b := make([]byte, 6)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// finishSource removes this invocation's private dir. After a successful
// build its source first becomes the seed copy for the next one, made 0700
// before it leaves the private dir (best effort: the seed only speeds up
// rsync, which --delete makes exact anyway). A mkdir lock serializes the
// swap, so a concurrent build cannot recreate the cache between the check
// and the mv, which would move the source into it; the cache is checked
// again inside the lock. A lock is held only for two renames, so one older
// than an hour was left by a killed run and is removed (-mmin means the same
// to GNU and BSD find; -mtime +0 does not).
func finishSource(o Options, ok bool) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	run, src, cache := remote.Quote(o.runDir), remote.Quote(o.SourceDir), remote.Quote(o.cacheDir)
	gate := o.sourceGate("build cleanup")
	// Hold the gate only for the renames. run and run.old match
	// source.run-*, so migration still refuses until rm -rf finishes.
	drop := ""
	if gate != "" {
		drop = "yoho_gate_drop\n"
	}
	script := "set -eu\n" + gate + drop + "rm -rf " + run + "\n"
	if ok {
		old, lock := remote.Quote(o.runDir+".old"), remote.Quote(o.cacheDir+".lock")
		script = "set -eu\n" + gate +
			"if [ -d " + lock + " ]; then find " + lock + " -prune -mmin +60 -exec rmdir {} \\; 2>/dev/null || true; fi\n" +
			"if mkdir " + lock + " 2>/dev/null; then\n" +
			"  rm -rf " + old + "\n" +
			"  if [ -e " + cache + " ]; then mv " + cache + " " + old + " || true; fi\n" +
			"  if [ ! -e " + cache + " ] && chmod 0700 " + src + "; then mv " + src + " " + cache + " || true; fi\n" +
			"  rmdir " + lock + " || true\n" +
			"fi\n" + drop +
			"rm -rf " + run + " " + old + "\n"
	}
	if err := o.Host.Run(ctx, remote.Cmd{Script: script}); err != nil {
		fmt.Fprintf(o.Out, "warning: could not clean up %s on %s: %v\n", o.SourceDir, o.Host.Name(), err)
	}
}

// sourceGate is the App directory gate prelude for writes under the
// canonical App directory (source.run-*, publishing source/): take the
// Destination gate for this script and refuse while an app_dir migration
// journal exists. Empty when App/Destination are unknown (tests, or a
// SourceDir set by the caller outside the App directory layout).
func (o Options) sourceGate(what string) string {
	if o.App == "" || o.Destination == "" {
		return ""
	}
	info, _ := json.Marshal(map[string]any{"performer": "yoho", "command": what, "time": time.Now().UTC()})
	return safepath.LockTaker(o.App, o.Destination, string(info), false)
}

func (o Options) sourceDir() string {
	if o.SourceDir != "" {
		return o.SourceDir
	}
	return SourceDir(o.App, o.Destination)
}

// RsyncArgv returns the rsync command syncing the transfer root (o.Dir when
// unset) to the Server. builder.exclude patterns are passed as written.
func RsyncArgv(o Options) ([]string, error) {
	excl := append([]string{".git", ".yoho/secrets*"}, o.Builder.Exclude...)
	argv := []string{"rsync", "-az", "--delete"}
	for _, e := range excl {
		argv = append(argv, "--exclude="+e)
	}
	if o.ExcludeFrom != "" {
		// NUL-separated, so names with spaces, newlines or leading # are safe.
		argv = append(argv, "--from0", "--exclude-from="+o.ExcludeFrom)
	}
	// Always: the run dir is seeded from the cache, so a file that is
	// excluded now (builder.exclude included) must be deleted, not kept.
	argv = append(argv, "--delete-excluded")
	root := o.root
	if root == "" {
		root = o.Dir
	}
	src := strings.TrimSuffix(root, "/") + "/"
	dst := o.sourceDir() + "/"
	switch h := remote.UnwrapHost(o.Host).(type) {
	case *remote.SSH:
		if o.RsyncTarget == "" {
			return append(argv, "-e", h.RshCommand(), src, h.Destination()+":"+dst), nil
		}
	case *remote.Local:
		if o.RsyncTarget == "" {
			return append(argv, src, dst), nil
		}
	}
	if o.RsyncTarget == "" {
		return nil, errors.New("builder.location=server: no rsync target for Server " + o.Host.Name())
	}
	user, host, port, err := remote.ParseTarget(o.RsyncTarget)
	if err != nil {
		return nil, err
	}
	rsh := "ssh -o BatchMode=yes"
	if port != 0 {
		rsh += fmt.Sprintf(" -p %d", port)
	}
	if strings.Contains(host, ":") {
		host = "[" + host + "]"
	}
	if user != "" {
		host = user + "@" + host
	}
	return append(argv, "-e", rsh, src, host+":"+dst), nil
}

// rsyncEscape makes a literal path safe as an rsync pattern. rsync treats
// *, ? and [ as wildcards, and honors backslash escapes only in a pattern
// that has a wildcard, so a path without one is used as is.
func rsyncEscape(p string) string {
	if !strings.ContainsAny(p, "*?[") {
		return p
	}
	return strings.NewReplacer(`\`, `\\`, "*", `\*`, "?", `\?`, "[", `\[`, "]", `\]`).Replace(p)
}

// writeExcludeFile writes NUL-separated patterns to a temp file; the caller
// removes it. It returns "" when there is nothing to exclude.
func writeExcludeFile(excl []string) (string, error) {
	if len(excl) == 0 {
		return "", nil
	}
	f, err := os.CreateTemp("", "yoho-rsync-exclude-*")
	if err != nil {
		return "", err
	}
	_, err = f.WriteString(strings.Join(excl, "\x00") + "\x00")
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		os.Remove(f.Name())
		return "", err
	}
	return f.Name(), nil
}

// privateDirCheck is a POSIX sh snippet failing unless dir is a directory
// (not a symlink) owned by the current user with no group or other
// permission bits. setgid and sticky bits are allowed.
func privateDirCheck(dir string) string {
	d := remote.Quote(dir)
	return "if [ ! -d " + d + " ] || [ -L " + d + " ] || [ ! -O " + d + " ] || " +
		"[ -n \"$(find " + d + " -prune \\( -perm -040 -o -perm -020 -o -perm -010 -o -perm -004 -o -perm -002 -o -perm -001 \\) -print)\" ]; then " +
		"echo " + remote.Quote(dir+" is not a private (0700) directory owned by this user") + " >&2; exit 1; fi\n"
}

// noRsync is the marker the Server probe prints when rsync is absent.
const noRsync = "yoho-no-rsync"

func syncSource(ctx context.Context, o Options, plan *sourcePlan) error {
	// One round trip: create this invocation's private dir (fresh, 0700,
	// checked before anything is copied into it), seed the source and probe
	// for rsync. The private dir is never an rsync destination, so -a cannot
	// widen its mode.
	run, src := remote.Quote(o.runDir), remote.Quote(o.sourceDir())
	script := "set -eu\n" + o.sourceGate("build") + "umask 077\nmkdir -p " + remote.Quote(path.Dir(o.runDir)) + "\nmkdir -m 0700 " + run + "\n" +
		privateDirCheck(o.runDir) + "mkdir " + src + "\n"
	if gate := o.sourceGate("build"); gate != "" {
		// The run dir now exists, and migration refuses while any
		// source.run-* does, so the slow copy needs no gate.
		script += "yoho_gate_drop\n"
	}
	if o.cacheDir != "" {
		// Seed from the last build's source so rsync only transfers changes.
		script += "if [ -d " + remote.Quote(o.cacheDir) + " ]; then cp -a " + remote.Quote(o.cacheDir) + "/. " + src + "/ 2>/dev/null || true; fi\n"
	}
	out, err := o.Host.Output(ctx, remote.Cmd{Script: script + "command -v rsync >/dev/null 2>&1 || echo " + noRsync})
	if err != nil {
		return err
	}
	if strings.Contains(out, noRsync) {
		return fmt.Errorf("rsync is missing on %s\nhint: run `yoho setup` or install rsync on the Server", o.Host.Name())
	}
	o.root = plan.root
	if o.ExcludeFrom, err = writeExcludeFile(plan.excludes); err != nil {
		return err
	}
	if o.ExcludeFrom != "" {
		defer os.Remove(o.ExcludeFrom)
	}
	argv, err := RsyncArgv(o)
	if err != nil {
		return err
	}
	fmt.Fprintf(o.Out, "Syncing %s (%d files, %d bytes) to %s:%s\n", plan.root, plan.files, plan.bytes, o.Host.Name(), o.sourceDir())
	if err := o.Exec(ctx, Command{Argv: argv, Stdout: o.Out, Stderr: o.Out}); err != nil {
		return fmt.Errorf("rsync source: %w", err)
	}
	return nil
}

// ServerScript returns the remote script and stdin building one Service on
// the Server.
func ServerScript(o Options, service string, svc types.ServiceConfig, ref string) (string, io.Reader, error) {
	local := localSpec(o, svc.Build)
	if isRemoteContext(local.context) {
		return serverScriptFrom(o, service, svc, local, ref)
	}
	root := o.root
	if root == "" {
		ins, err := allInputs(o, []string{service})
		if err != nil {
			return "", nil, err
		}
		if root, _, err = transferRoot(o, ins); err != nil {
			return "", nil, err
		}
	}
	// Inputs map to <source>/<path relative to the transfer root>, as
	// planSource kept them: directories through symlinks, files by the name
	// as written (a symlinked Dockerfile keeps its .dockerignore beside it).
	toRemote := func(p string) (string, error) {
		pp, err := serverPath(p)
		if err != nil {
			return "", err
		}
		if !within(root, pp) {
			return "", fmt.Errorf("%s is outside %s and is not synced to the Server", p, root)
		}
		return path.Join(o.sourceDir(), relTo(root, pp)), nil
	}
	var s spec
	var err error
	if s.context, err = toRemote(local.context); err != nil {
		return "", nil, err
	}
	s.dockerfile, s.inline = local.dockerfile, local.inline
	if s.dockerfile != "" && s.dockerfile != "-" {
		if s.dockerfile, err = toRemote(s.dockerfile); err != nil {
			return "", nil, err
		}
	}
	return serverScriptFrom(o, service, svc, s, ref, toRemote)
}

func serverScriptFrom(o Options, service string, svc types.ServiceConfig, s spec, ref string, mapPath ...func(string) (string, error)) (string, io.Reader, error) {
	mp := func(p string) (string, error) { return "", fmt.Errorf("%s cannot be used on the Server", p) }
	if len(mapPath) > 0 {
		mp = mapPath[0]
	}
	flags, err := buildArgs(o, service, svc.Build, s, ref, mp)
	if err != nil {
		return "", nil, err
	}
	script := "set -eu\nDOCKER_BUILDKIT=1 docker build " + remote.QuoteArgs(flags...)
	var stdin io.Reader
	if s.inline != "" {
		stdin = strings.NewReader(s.inline)
	}
	return script, stdin, nil
}

func buildOnServer(ctx context.Context, o Options, service string, svc types.ServiceConfig, ref string) (string, error) {
	script, stdin, err := ServerScript(o, service, svc, ref)
	if err != nil {
		return "", err
	}
	env, err := envMap(o.BuildEnv)
	if err != nil {
		return "", err
	}
	if err := o.Host.Run(ctx, remote.Cmd{Script: script, Stdin: stdin, Env: env, Stdout: o.Out, Stderr: o.Out}); err != nil {
		return "", err
	}
	id, err := o.Host.Output(ctx, remote.Cmd{Script: "docker image inspect --format '{{.Id}}' " + remote.Quote(ref)})
	if err != nil {
		return "", nil
	}
	return id, nil
}

func envMap(kv []string) (map[string]string, error) {
	if len(kv) == 0 {
		return nil, nil
	}
	m := make(map[string]string, len(kv))
	for _, e := range kv {
		k, v, ok := strings.Cut(e, "=")
		if !ok || k == "" {
			return nil, errors.New("build env entry is not KEY=value")
		}
		m[k] = v
	}
	return m, nil
}

// ServerPlatform returns the Server's platform, e.g. linux/amd64.
func ServerPlatform(ctx context.Context, h remote.Host) (string, error) {
	out, err := h.Output(ctx, remote.Cmd{Script: `docker version -f '{{.Server.Os}}/{{.Server.Arch}}' 2>/dev/null || { printf '%s/' "$(uname -s | tr A-Z a-z)"; uname -m; }`})
	if err != nil {
		return "", fmt.Errorf("detect platform of %s: %w", h.Name(), err)
	}
	return NormalizePlatform(out)
}

// NormalizePlatform maps os/uname-arch to a docker platform.
func NormalizePlatform(s string) (string, error) {
	osName, arch, ok := strings.Cut(strings.TrimSpace(s), "/")
	if !ok || osName == "" || arch == "" {
		return "", fmt.Errorf("unrecognized platform %q", s)
	}
	switch arch {
	case "x86_64", "amd64":
		arch = "amd64"
	case "aarch64", "arm64", "armv8l":
		arch = "arm64"
	case "armv7l", "armhf", "arm":
		arch = "arm/v7"
	case "armv6l":
		arch = "arm/v6"
	case "i386", "i686", "386":
		arch = "386"
	}
	return osName + "/" + arch, nil
}

func sortedKeys[M ~map[string]V, V any](m M) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func osExec(ctx context.Context, c Command) error {
	cmd := exec.CommandContext(ctx, c.Argv[0], c.Argv[1:]...)
	cmd.Env = append(os.Environ(), c.Env...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = c.Stdin, c.Stdout, c.Stderr
	return cmd.Run()
}
