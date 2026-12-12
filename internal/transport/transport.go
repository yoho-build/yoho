// Package transport ships locally built images to Servers.
//
// Mode auto walks a ladder per Server, in parallel across Servers:
//  1. skip: every image is already on the Server with the same content;
//  2. pussh: `docker pussh` (unregistry) when the plugin is installed locally
//     and the Server's Docker uses the containerd image store;
//  3. load: `docker save | gzip` streamed over ssh into `docker load`;
//  4. registry: `docker push` locally, `docker pull` on the Server (only when
//     a registry is configured).
//
// Explicit modes (pussh, load, registry) use only that method after the
// skip check.
package transport

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/yoho-build/yoho/internal/build"
	"github.com/yoho-build/yoho/internal/config"
	"github.com/yoho-build/yoho/internal/remote"
)

// Methods reported per Server.
const (
	MethodSkip     = "skip"
	MethodPussh    = "pussh"
	MethodLayers   = "layers"
	MethodLoad     = "load"
	MethodRegistry = "registry"
	// MethodDirect: streamed from the remote Builder to the Server
	// (builder.direct); the image never reaches this machine.
	MethodDirect = "direct"
)

// Command is a local process invocation.
type Command struct {
	Argv   []string
	Stdin  io.Reader
	Stdout io.Writer
	Stderr io.Writer
}

// Exec runs a local command.
type Exec func(ctx context.Context, c Command) error

// PushOptions configures Push.
type PushOptions struct {
	// Images are local image references (name:tag).
	Images []string
	Hosts  []remote.Host
	// Targets maps Host name -> ssh target [user@]host[:port] for pussh.
	// Default: Target() of *remote.SSH Hosts.
	Targets map[string]string
	// Mode: auto (default), pussh, load, registry.
	Mode     string
	Registry *config.Registry
	// RegistryPassword is the resolved registry.password_secret value. Sent
	// only on stdin to `docker login --password-stdin`.
	RegistryPassword string
	Out              io.Writer
	// Platform of the Servers, e.g. linux/amd64. Passed to `docker save
	// --platform` (Docker 28+) because a local containerd image store
	// otherwise exports the whole multi-platform index, which fails to load
	// when only one platform's layers are present.
	Platform string
	// Engine that built Images: docker (default) or container (Apple
	// container's store; see build.Image.Engine). container images ship by
	// load only: pussh and registry need them in the local Docker.
	Engine string
	// Exec runs local commands. Default os/exec.
	Exec Exec
	// OnDecision reports transport choices and fallback hints, including in JSON output.
	OnDecision func(host string, decision Decision)
	// ForceLoad routes both Docker and Apple container shipping through guarded
	// `docker load` (skipping out-of-band `pussh` and container layer-pull)
	// when a Destination lock TTL is active.
	ForceLoad bool
	// LocalRefs maps final Server image ref -> local attempt-scoped tag built
	// for this invocation. Local inspection and export use LocalRefs[ref] while
	// Server comparison and final tagging use ref.
	LocalRefs map[string]string
}

// Result is the outcome for one Server.
type Result struct {
	Host   string
	Method string
	// Bytes sent over the operator's link by load (gzip for Docker, tar for
	// Apple container); 0 for
	// skip, and unknown (0) for pussh and registry.
	Bytes    int64
	Duration time.Duration
}

// Push ships images to all Hosts in parallel and returns the method used
// per Host (same order as Hosts). Errors from all Hosts are joined.
func Push(ctx context.Context, o PushOptions) ([]Result, error) {
	if o.Exec == nil {
		o.Exec = osExec
	}
	if o.Out == nil {
		o.Out = io.Discard
	}
	if err := validateMode(o.Mode, o.Engine); err != nil {
		return nil, err
	}
	if o.Mode == "" {
		o.Mode = "auto"
	}
	if len(o.Images) == 0 {
		return nil, nil
	}
	p := &pusher{o: o, out: &syncWriter{w: o.Out}}
	ids, err := p.localIDs(ctx)
	if err != nil {
		return nil, err
	}
	p.ids = ids

	results := make([]Result, len(o.Hosts))
	errs := make([]error, len(o.Hosts))
	var wg sync.WaitGroup
	for i, h := range o.Hosts {
		wg.Add(1)
		go func() {
			defer wg.Done()
			start := time.Now()
			m, n, err := p.pushHost(ctx, h)
			results[i] = Result{Host: h.Name(), Method: m, Bytes: n, Duration: time.Since(start)}
			if err != nil {
				errs[i] = fmt.Errorf("push images to %s: %w", h.Name(), err)
				return
			}
			if m == MethodSkip {
				fmt.Fprintf(p.out, "%s: images already present\n", h.Name())
			} else {
				fmt.Fprintf(p.out, "%s: images shipped via %s\n", h.Name(), m)
			}
		}()
	}
	wg.Wait()
	return results, errors.Join(errs...)
}

// ValidateEngineMode checks that the transport can read the build engine's store.
func ValidateEngineMode(engine, mode string) error {
	if engine == EngineContainer && (mode == MethodPussh || mode == MethodRegistry) {
		return fmt.Errorf("transport mode %s needs images in the local Docker; images built with Apple container ship via load (set transport.mode: auto or load, or builder.engine: docker)", mode)
	}
	return nil
}

// PusshTarget checks that h provides the SSH target needed by docker pussh.
func PusshTarget(h remote.Host) error {
	if sshTarget(h) == "" {
		return errors.New("no ssh target")
	}
	return nil
}

func sshTarget(h remote.Host) string {
	if s, ok := remote.UnwrapHost(h).(interface{ Target() string }); ok {
		return s.Target()
	}
	return ""
}

func (p *pusher) localRef(img string) string {
	if r := p.o.LocalRefs[img]; r != "" {
		return r
	}
	return img
}

func (p *pusher) localRefs(imgs []string) []string {
	out := make([]string, len(imgs))
	for i, img := range imgs {
		out[i] = p.localRef(img)
	}
	return out
}

func (p *pusher) loadScript(imgs []string) string {
	var retags []string
	for _, img := range imgs {
		lr := p.localRef(img)
		if lr != img {
			retags = append(retags, "docker tag "+remote.QuoteArgs(lr, img)+"\ndocker image rm "+remote.Quote(lr)+" >/dev/null 2>&1 || true")
		}
	}
	if len(retags) == 0 {
		return LoadScript
	}
	return "set -eu\n" + LoadScript + "\n" + strings.Join(retags, "\n")
}

type pusher struct {
	o   PushOptions
	out io.Writer
	ids map[string]string // image -> Fingerprint

	pusshOnce sync.Once
	pusshOK   bool

	regOnce sync.Once
	regErr  error

	saveOnce     sync.Once
	saveHasPlatf bool
}

// saveArgv returns `docker save` argv, adding --platform when supported.
func (p *pusher) saveArgv(ctx context.Context, imgs []string) []string {
	argv := []string{"docker", "save"}
	if p.o.Platform == "" {
		return append(argv, imgs...)
	}
	p.saveOnce.Do(func() {
		var help bytes.Buffer
		_ = p.o.Exec(ctx, Command{Argv: []string{"docker", "save", "--help"}, Stdout: &help, Stderr: &help})
		p.saveHasPlatf = strings.Contains(help.String(), "--platform")
	})
	if p.saveHasPlatf {
		argv = append(argv, "--platform", p.o.Platform)
	}
	return append(argv, imgs...)
}

// Fingerprint identifies image content across image stores; see
// build.Fingerprint.
const Fingerprint = build.Fingerprint

// localIDs returns each image's Fingerprint, for the Servers' platform when
// set (falls back to the default platform on Docker without --platform).
func (p *pusher) localIDs(ctx context.Context) (map[string]string, error) {
	if p.o.Engine == EngineContainer {
		return p.containerIDs(ctx)
	}
	localImgs := p.localRefs(p.o.Images)
	inspect := func(extra ...string) ([]string, error) {
		var out bytes.Buffer
		argv := append(append([]string{"docker", "image", "inspect"}, extra...), "--format", Fingerprint)
		err := p.o.Exec(ctx, Command{Argv: append(argv, localImgs...), Stdout: &out, Stderr: io.Discard})
		lines := strings.Split(strings.TrimSpace(out.String()), "\n")
		if err == nil && len(lines) != len(localImgs) {
			err = fmt.Errorf("docker image inspect returned %d results for %d images", len(lines), len(localImgs))
		}
		return lines, err
	}
	var fps []string
	var err error
	if p.o.Platform != "" {
		fps, err = inspect("--platform", p.o.Platform)
	}
	if fps == nil || err != nil {
		if fps, err = inspect(); err != nil {
			return nil, fmt.Errorf("images not found locally (%s): %w", strings.Join(localImgs, ", "), err)
		}
	}
	res := map[string]string{}
	for i, img := range p.o.Images {
		res[img] = strings.TrimSpace(fps[i])
	}
	return res, nil
}

// missing returns images not present on h with the same content.
func (p *pusher) missing(ctx context.Context, h remote.Host) []string {
	var miss []string
	for _, img := range p.o.Images {
		fp, err := h.Output(ctx, remote.Cmd{Script: "docker image inspect --format " + remote.Quote(Fingerprint) + " " + remote.Quote(img) + " 2>/dev/null", ReadOnly: true})
		if err != nil || strings.TrimSpace(fp) != p.ids[img] {
			miss = append(miss, img)
		}
	}
	return miss
}

func (p *pusher) target(h remote.Host) string {
	if t := p.o.Targets[h.Name()]; t != "" {
		return t
	}
	return sshTarget(h)
}

func (p *pusher) pushHost(ctx context.Context, h remote.Host) (string, int64, error) {
	imgs := p.missing(ctx, h)
	if len(imgs) == 0 {
		return MethodSkip, 0, nil
	}
	mode := p.o.Mode
	if p.o.Engine == EngineContainer {
		return p.pushContainer(ctx, h, imgs)
	}
	var errs []error

	if !p.o.ForceLoad && (mode == "auto" || mode == MethodPussh) {
		err := p.pussh(ctx, h, imgs)
		if err == nil {
			return MethodPussh, 0, nil
		}
		if mode == MethodPussh {
			return MethodPussh, 0, err
		}
		var unavailable *unavailableError
		if errors.As(err, &unavailable) {
			p.report(h, unavailable.decision)
		} else {
			p.report(h, Fallback("pussh"))
		}
		errs = append(errs, err)
	}
	if mode == "auto" || mode == MethodLoad {
		n, err := p.load(ctx, h, imgs)
		if err == nil {
			return MethodLoad, n, nil
		}
		if mode == MethodLoad || p.o.Registry == nil {
			return MethodLoad, n, err
		}
		p.report(h, Fallback("load"))
		errs = append(errs, err)
	}
	if err := p.registry(ctx, h, imgs); err != nil {
		return MethodRegistry, 0, errors.Join(append(errs, err)...)
	}
	return MethodRegistry, 0, nil
}

// LocalPusshAvailable reports whether the local `docker pussh` CLI plugin is
// installed and usable. `docker pussh --help` cannot be used: Docker exits 0
// for `--help` on any unknown subcommand, so a missing plugin looks installed.
func LocalPusshAvailable(ctx context.Context, execFn Exec) bool {
	if execFn == nil {
		execFn = osExec
	}
	var out bytes.Buffer
	err := execFn(ctx, Command{
		Argv:   []string{"docker", "info", "--format", "{{json .ClientInfo.Plugins}}"},
		Stdout: &out,
		Stderr: io.Discard,
	})
	if err != nil {
		return false
	}
	return pusshInPlugins(out.Bytes())
}

// pusshInPlugins reports whether Docker's ClientInfo.Plugins JSON lists a
// pussh plugin with an empty Err. Empty output and invalid JSON are not installed.
func pusshInPlugins(out []byte) bool {
	out = bytes.TrimSpace(out)
	if len(out) == 0 {
		return false
	}
	var plugins []struct {
		Name string
		Err  string
	}
	if json.Unmarshal(out, &plugins) != nil {
		return false
	}
	for _, p := range plugins {
		if p.Name == "pussh" && p.Err == "" {
			return true
		}
	}
	return false
}

// ServerContainerdImageStore reports whether Docker on h uses the containerd
// image store (required by pussh / unregistry).
func ServerContainerdImageStore(ctx context.Context, h remote.Host) (bool, error) {
	ds, err := h.Output(ctx, remote.Cmd{Script: "docker info --format '{{json .DriverStatus}}'"})
	if err != nil {
		return false, fmt.Errorf("docker info: %w", err)
	}
	return strings.Contains(ds, "io.containerd.snapshotter"), nil
}

// pussh needs the local plugin, an ssh target and the containerd image store
// on the Server (unregistry stores blobs in containerd).
func (p *pusher) pussh(ctx context.Context, h remote.Host, imgs []string) error {
	d := p.pusshDecision(ctx, h)
	if d.Mode != MethodPussh {
		return &unavailableError{d}
	}
	t := p.target(h)
	for _, img := range imgs {
		if err := p.o.Exec(ctx, Command{Argv: []string{"docker", "pussh", img, t}, Stdout: p.out, Stderr: p.out}); err != nil {
			return fmt.Errorf("docker pussh %s: %w", img, err)
		}
	}
	return nil
}

// save writes `docker save imgs | gzip` to w.
func (p *pusher) save(ctx context.Context, imgs []string, w io.Writer) error {
	gz, _ := gzip.NewWriterLevel(w, gzip.BestSpeed)
	var stderr bytes.Buffer
	err := p.o.Exec(ctx, Command{Argv: p.saveArgv(ctx, imgs), Stdout: gz, Stderr: &stderr})
	if cerr := gz.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		err = fmt.Errorf("docker save: %w %s", err, strings.TrimSpace(stderr.String()))
	}
	return err
}

// LocalFingerprints returns the Fingerprint of each image in the local
// Docker for platform (scoped deploys ask the Gate which ones it lacks).
func LocalFingerprints(ctx context.Context, images []string, platform string) (map[string]string, error) {
	p := &pusher{o: PushOptions{Images: images, Platform: platform, Exec: osExec}}
	return p.localIDs(ctx)
}

// SaveArchive writes the gzipped `docker save` archive of images (for
// platform) to w: the stream a scoped deploy sends the Gate.
func SaveArchive(ctx context.Context, images []string, platform string, w io.Writer) error {
	p := &pusher{o: PushOptions{Images: images, Platform: platform, Exec: osExec}}
	return p.save(ctx, images, w)
}

// PushRegistry pushes images from the local Docker to their registry with
// the local docker login (scoped deploys: the Gate then pulls them).
func PushRegistry(ctx context.Context, images []string, out io.Writer) error {
	for _, img := range images {
		if err := osExec(ctx, Command{Argv: []string{"docker", "push", "-q", img}, Stdout: out, Stderr: out}); err != nil {
			return fmt.Errorf("docker push %s: %w", img, err)
		}
	}
	return nil
}

// LoadScript is the Server side of save|load. docker load detects gzip.
const LoadScript = "docker load"

// load streams `docker save imgs | gzip` into `docker load` on h and returns
// the number of compressed bytes it sent.
func (p *pusher) load(ctx context.Context, h remote.Host, imgs []string) (int64, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	pr, pw := io.Pipe()
	saveErr := make(chan error, 1)
	cw := &countWriter{w: pw}
	go func() {
		err := p.save(ctx, p.localRefs(imgs), cw)
		pw.CloseWithError(err)
		saveErr <- err
	}()
	runErr := h.Run(ctx, remote.Cmd{Script: p.loadScript(imgs), Stdin: pr})
	// Unblock save if load ended early.
	pr.CloseWithError(errors.New("docker load ended"))
	if runErr != nil {
		cancel()
		<-saveErr
		return cw.n.Load(), runErr
	}
	err := <-saveErr
	return cw.n.Load(), err
}

// countWriter counts bytes written to w. Safe to read after the writer stops.
type countWriter struct {
	w io.Writer
	n atomic.Int64
}

func (c *countWriter) Write(b []byte) (int, error) {
	n, err := c.w.Write(b)
	c.n.Add(int64(n))
	return n, err
}

func (p *pusher) registry(ctx context.Context, h remote.Host, imgs []string) error {
	r := p.o.Registry
	if r == nil {
		return errors.New("no registry configured")
	}
	for _, img := range imgs {
		if !strings.HasPrefix(img, strings.TrimSuffix(firstNonEmpty(r.Prefix, r.Server), "/")+"/") {
			return fmt.Errorf("image %s is not under registry %s", img, firstNonEmpty(r.Prefix, r.Server))
		}
	}
	p.regOnce.Do(func() {
		if err := p.login(ctx, nil); err != nil {
			p.regErr = err
			return
		}
		for _, img := range p.o.Images {
			if err := p.o.Exec(ctx, Command{Argv: []string{"docker", "push", img}, Stdout: p.out, Stderr: p.out}); err != nil {
				p.regErr = fmt.Errorf("docker push %s: %w", img, err)
				return
			}
		}
	})
	if p.regErr != nil {
		return p.regErr
	}
	if err := p.login(ctx, h); err != nil {
		return err
	}
	script := "set -eu"
	for _, img := range imgs {
		script += "\ndocker pull " + remote.Quote(img)
	}
	return h.Run(ctx, remote.Cmd{Script: script, Stdout: p.out, Stderr: p.out})
}

// login runs docker login locally (h nil) or on h, password on stdin only.
func (p *pusher) login(ctx context.Context, h remote.Host) error {
	r := p.o.Registry
	if r.Username == "" || p.o.RegistryPassword == "" {
		return nil // public or already logged in
	}
	server := r.Server
	if server == "" {
		server, _, _ = strings.Cut(r.Prefix, "/")
	}
	args := []string{"docker", "login", server, "--username", r.Username, "--password-stdin"}
	if h == nil {
		var stderr bytes.Buffer
		if err := p.o.Exec(ctx, Command{Argv: args, Stdin: strings.NewReader(p.o.RegistryPassword), Stdout: io.Discard, Stderr: &stderr}); err != nil {
			return fmt.Errorf("docker login %s: %w %s", server, err, strings.TrimSpace(stderr.String()))
		}
		return nil
	}
	return h.Run(ctx, remote.Cmd{Script: remote.QuoteArgs(args...) + " >/dev/null", Stdin: strings.NewReader(p.o.RegistryPassword)})
}

func firstNonEmpty(a ...string) string {
	for _, s := range a {
		if s != "" {
			return s
		}
	}
	return ""
}

type syncWriter struct {
	mu sync.Mutex
	w  io.Writer
}

func (s *syncWriter) Write(b []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.w.Write(b)
}

func osExec(ctx context.Context, c Command) error {
	cmd := exec.CommandContext(ctx, c.Argv[0], c.Argv[1:]...)
	cmd.Env = os.Environ()
	cmd.Stdin, cmd.Stdout, cmd.Stderr = c.Stdin, c.Stdout, c.Stderr
	return cmd.Run()
}

type unavailableError struct{ decision Decision }

func (e *unavailableError) Error() string { return e.decision.Reason }
func hasContainerd(status string) bool    { return strings.Contains(status, "io.containerd.snapshotter") }
