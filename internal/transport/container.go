package transport

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/yoho-build/yoho/internal/build"
	"github.com/yoho-build/yoho/internal/remote"
)

// Images built by Apple's container CLI live in its own store. They ship via
// `container image save` (an OCI layout archive) into `docker load` on the
// Server. Docker's classic overlay2 store (e.g. Docker 27) cannot load a
// pure OCI layout ("open .../blobs/json: no such file or directory"), so the
// archive gets a docker-archive manifest.json pointing at the OCI blobs;
// both store kinds load that and tag it with RepoTags.

// EngineContainer marks images in Apple container's store (build.Image.Engine).
const EngineContainer = build.EngineContainer

func (p *pusher) buildExec() build.Exec {
	return func(ctx context.Context, c build.Command) error {
		return p.o.Exec(ctx, Command{Argv: c.Argv, Stdin: c.Stdin, Stdout: c.Stdout, Stderr: c.Stderr})
	}
}

// containerIDs returns each image's Fingerprint from container's store.
func (p *pusher) containerIDs(ctx context.Context) (map[string]string, error) {
	res := map[string]string{}
	for _, img := range p.o.Images {
		lr := p.localRef(img)
		ci, err := build.InspectContainerImage(ctx, p.buildExec(), lr)
		if err != nil {
			return nil, fmt.Errorf("image not found in container's store: %w", err)
		}
		v, ok := ci.Variant(p.o.Platform)
		if !ok {
			return nil, fmt.Errorf("image %s has no %s variant in container's store", lr, platformOr(p.o.Platform, "single"))
		}
		res[img] = v.Fingerprint
	}
	return res, nil
}

func platformOr(p, def string) string {
	if p == "" {
		return def
	}
	return p
}

// ContainerSaveArgv is the local export of imgs to out.
func ContainerSaveArgv(platform, out string, imgs []string) []string {
	argv := []string{"container", "image", "save"}
	if platform != "" {
		argv = append(argv, "--platform", platform)
	}
	return append(append(argv, "--output", out), imgs...)
}

// ArchiveIDs are the candidate image IDs of one ref in a saved archive: the
// top-level manifest (or index) digest is the ID on Docker's containerd image
// store, the config digest the ID on the classic overlay2 store.
type ArchiveIDs struct {
	Manifest string
	Config   string
}

// ContainerLoadScript loads a docker archive from stdin and makes sure each
// ref exists, tagging it from the manifest digest (containerd store) or the
// config digest (classic store) if the loader named it differently.
func ContainerLoadScript(ids map[string]ArchiveIDs, refs []string) string {
	s := "set -eu\ndocker load"
	for _, ref := range refs {
		id, ok := ids[ref]
		if !ok || (id.Manifest == "" && id.Config == "") {
			continue
		}
		q := remote.Quote(ref)
		s += "\ndocker image inspect " + q + " >/dev/null 2>&1"
		for _, d := range []string{id.Manifest, id.Config} {
			if d != "" {
				s += " || docker tag " + remote.Quote(d) + " " + q + " >/dev/null 2>&1"
			}
		}
		s += " || { echo " + remote.Quote("yoho: docker load did not create image "+ref+" (no image with the manifest or config digest to tag)") + " >&2; exit 1; }"
	}
	return s
}

// saveContainerTar exports imgs from Apple container's store once into a
// private 0600 temp tar file (container cannot write the archive to stdout).
func (p *pusher) saveContainerTar(ctx context.Context, imgs []string) (*os.File, func(), error) {
	dir, err := os.MkdirTemp("", "yoho-images-") // 0700
	if err != nil {
		return nil, nil, err
	}
	cleanup := func() { os.RemoveAll(dir) }
	archive := filepath.Join(dir, "images.tar")
	var stderr bytes.Buffer
	// container prints saved refs on stdout; discard.
	if err := p.o.Exec(ctx, Command{Argv: ContainerSaveArgv(p.o.Platform, archive, imgs), Stdout: io.Discard, Stderr: &stderr}); err != nil {
		cleanup()
		return nil, nil, fmt.Errorf("container image save: %w %s", err, strings.TrimSpace(stderr.String()))
	}
	if err := os.Chmod(archive, 0o600); err != nil {
		cleanup()
		return nil, nil, err
	}
	f, err := os.Open(archive)
	if err != nil {
		cleanup()
		return nil, nil, err
	}
	return f, func() {
		f.Close()
		cleanup()
	}, nil
}

// pushContainer ships Apple container images: in auto mode it tries layer-aware
// docker pull over an SSH reverse tunnel to an ephemeral local OCI registry,
// falling back to streaming the already-exported tar into `docker load`.
func (p *pusher) pushContainer(ctx context.Context, h remote.Host, imgs []string) (string, int64, error) {
	localImgs := p.localRefs(imgs)
	f, cleanup, err := p.saveContainerTar(ctx, localImgs)
	if err != nil {
		return MethodLoad, 0, err
	}
	defer cleanup()

	if p.o.Mode != MethodLoad && !p.o.ForceLoad {
		n, perr := p.pullContainer(ctx, h, f, imgs)
		if perr == nil {
			p.report(h, Decision{Mode: MethodLayers, Reason: "Apple container layer-aware pull over SSH tunnel"})
			return MethodLayers, n, nil
		}
		var u *unavailableError
		if errors.As(perr, &u) {
			p.report(h, u.decision)
		} else {
			p.report(h, Fallback("container-pull"))
		}
	}
	n, err := p.streamContainerTar(ctx, h, f, imgs)
	return MethodLoad, n, err
}

// pullContainer serves the indexed OCI layout over a loopback HTTP registry
// forwarded to h via SSH reverse port forwarding so Docker on h skips any
// layer digest already present in its store.
func (p *pusher) pullContainer(ctx context.Context, h remote.Host, f *os.File, imgs []string) (int64, error) {
	rf, ok := remote.UnwrapHost(h).(remote.ReverseForwarder)
	if !ok {
		return 0, &unavailableError{Fallback("container")}
	}
	arc, err := IndexOCIArchive(f, p.o.Platform, imgs)
	if err != nil {
		return 0, &unavailableError{Fallback("container")}
	}
	reg, err := startOCIRegistry(f, arc, imgs)
	if err != nil {
		return 0, &unavailableError{Fallback("container-forward")}
	}
	defer reg.Close()

	remotePort, cancelFwd, err := rf.ForwardRemote(ctx, reg.Addr())
	if err != nil {
		return 0, &unavailableError{Fallback("container-forward")}
	}
	defer cancelFwd()

	pullRefs := make([]string, len(imgs))
	var b strings.Builder
	b.WriteString("set -eu\ncleanup() {\n")
	for i := range imgs {
		pullRefs[i] = reg.PullRef(remotePort, i)
		b.WriteString("  docker image rm -f ")
		b.WriteString(remote.Quote(pullRefs[i]))
		b.WriteString(" >/dev/null 2>&1 || true\n")
	}
	b.WriteString("}\ntrap cleanup EXIT\n")
	for i, img := range imgs {
		b.WriteString("docker pull -q ")
		b.WriteString(remote.Quote(pullRefs[i]))
		b.WriteString(" >/dev/null\ndocker tag ")
		b.WriteString(remote.Quote(pullRefs[i]))
		b.WriteString(" ")
		b.WriteString(remote.Quote(img))
		b.WriteByte('\n')
	}
	if err := h.Run(ctx, remote.Cmd{Script: b.String(), Stdout: p.out, Stderr: p.out}); err != nil {
		return reg.BytesSent(), &unavailableError{Fallback("container-pull")}
	}
	return reg.BytesSent(), nil
}

// streamContainerTar streams an already-exported container OCI tar (with a
// docker-archive manifest.json appended) into `docker load` on h.
func (p *pusher) streamContainerTar(ctx context.Context, h remote.Host, f *os.File, imgs []string) (int64, error) {
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return 0, err
	}
	localImgs := p.localRefs(imgs)
	rawIDs, extra, err := DockerArchiveManifest(f, p.o.Platform, localImgs)
	if err != nil {
		return 0, err
	}
	ids := make(map[string]ArchiveIDs, len(imgs))
	var cleanupAttempt []string
	for i, img := range imgs {
		lr := localImgs[i]
		id, ok := rawIDs[lr]
		if !ok {
			return 0, fmt.Errorf("image archive does not contain %s", lr)
		}
		ids[img] = id
		if lr != img {
			cleanupAttempt = append(cleanupAttempt, "docker image rm "+remote.Quote(lr)+" >/dev/null 2>&1 || true")
		}
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return 0, err
	}

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	pr, pw := io.Pipe()
	writeErr := make(chan error, 1)
	cw := &countWriter{w: pw}
	go func() {
		err := appendTar(cw, f, extra)
		pw.CloseWithError(err)
		writeErr <- err
	}()
	script := ContainerLoadScript(ids, imgs)
	if len(cleanupAttempt) > 0 {
		script += "\n" + strings.Join(cleanupAttempt, "\n")
	}
	runErr := h.Run(ctx, remote.Cmd{Script: script, Stdin: pr, Stdout: p.out, Stderr: p.out})
	pr.CloseWithError(errors.New("docker load ended"))
	if runErr != nil {
		cancel()
		<-writeErr
		return cw.n.Load(), runErr
	}
	err = <-writeErr
	return cw.n.Load(), err
}

// appendTar copies the tar in r to w, normalizing the image names in
// index.json and adding manifest.json when non-nil.
func appendTar(w io.Writer, r io.Reader, manifest []byte) error {
	tr := tar.NewReader(r)
	tw := tar.NewWriter(w)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return fmt.Errorf("read image archive: %w", err)
		}
		if hdr.Typeflag == tar.TypeReg && strings.TrimPrefix(hdr.Name, "./") == "index.json" && hdr.Size <= 1<<20 {
			b, err := io.ReadAll(tr)
			if err != nil {
				return err
			}
			if b, err = RewriteIndexNames(b); err != nil {
				return err
			}
			h := *hdr
			h.Size = int64(len(b))
			if err := tw.WriteHeader(&h); err != nil {
				return err
			}
			if _, err := tw.Write(b); err != nil {
				return err
			}
			continue
		}
		if err := tw.WriteHeader(hdr); err != nil {
			return err
		}
		if _, err := io.Copy(tw, tr); err != nil {
			return err
		}
	}
	if manifest != nil {
		if err := tw.WriteHeader(&tar.Header{Name: "manifest.json", Mode: 0o644, Size: int64(len(manifest)), Typeflag: tar.TypeReg}); err != nil {
			return err
		}
		if _, err := tw.Write(manifest); err != nil {
			return err
		}
	}
	return tw.Close()
}

// RewriteIndexNames sets every io.containerd.image.name annotation in an OCI
// index.json to the fully qualified reference. Apple's container writes the
// name as given (yoho/app:tag), which Docker's containerd store registers
// literally and then cannot find. org.opencontainers.image.ref.name and all
// other fields are left untouched.
func RewriteIndexNames(b []byte) ([]byte, error) {
	var idx map[string]json.RawMessage
	if err := json.Unmarshal(b, &idx); err != nil {
		return nil, fmt.Errorf("parse index.json: %w", err)
	}
	var ms []map[string]json.RawMessage
	if err := json.Unmarshal(idx["manifests"], &ms); err != nil {
		return nil, fmt.Errorf("parse index.json manifests: %w", err)
	}
	for _, m := range ms {
		raw, ok := m["annotations"]
		if !ok {
			continue
		}
		var ann map[string]json.RawMessage
		if err := json.Unmarshal(raw, &ann); err != nil {
			return nil, fmt.Errorf("parse index.json annotations: %w", err)
		}
		var name string
		if json.Unmarshal(ann[containerdNameKey], &name) != nil || name == "" {
			continue
		}
		q, err := json.Marshal(qualifyRef(name))
		if err != nil {
			return nil, err
		}
		ann[containerdNameKey] = q
		if m["annotations"], err = json.Marshal(ann); err != nil {
			return nil, err
		}
	}
	var err error
	if idx["manifests"], err = json.Marshal(ms); err != nil {
		return nil, err
	}
	return json.Marshal(idx)
}

const containerdNameKey = "io.containerd.image.name"

type ociDescriptor struct {
	MediaType   string            `json:"mediaType"`
	Digest      string            `json:"digest"`
	Annotations map[string]string `json:"annotations"`
	Platform    *struct {
		OS           string `json:"os"`
		Architecture string `json:"architecture"`
		Variant      string `json:"variant"`
	} `json:"platform"`
}

type ociIndex struct {
	Manifests []ociDescriptor `json:"manifests"`
	// Image manifest fields (same struct for brevity).
	Config *ociDescriptor  `json:"config"`
	Layers []ociDescriptor `json:"layers"`
}

type dockerManifestEntry struct {
	Config   string
	RepoTags []string
	Layers   []string
}

// DockerArchiveManifest reads an OCI layout archive and returns ref ->
// image IDs for refs, plus the docker-archive manifest.json to append
// (nil when the archive already has one).
func DockerArchiveManifest(r io.Reader, platform string, refs []string) (map[string]ArchiveIDs, []byte, error) {
	const maxMeta = 1 << 20
	files := map[string][]byte{}
	tr := tar.NewReader(r)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, nil, fmt.Errorf("read image archive: %w", err)
		}
		if hdr.Typeflag != tar.TypeReg || hdr.Size > maxMeta {
			continue // layers
		}
		b, err := io.ReadAll(tr)
		if err != nil {
			return nil, nil, err
		}
		files[strings.TrimPrefix(hdr.Name, "./")] = b
	}
	configs := map[string]ArchiveIDs{}
	if b, ok := files["manifest.json"]; ok {
		var entries []dockerManifestEntry
		if err := json.Unmarshal(b, &entries); err != nil {
			return nil, nil, fmt.Errorf("parse manifest.json: %w", err)
		}
		for _, e := range entries {
			for _, t := range e.RepoTags {
				cfg := "sha256:" + path0(e.Config)
				configs[normalizeRef(t)] = ArchiveIDs{Manifest: cfg, Config: cfg}
			}
		}
		return pick(configs, refs), nil, nil
	}
	b, ok := files["index.json"]
	if !ok {
		return nil, nil, errors.New("image archive has neither index.json nor manifest.json")
	}
	var idx ociIndex
	if err := json.Unmarshal(b, &idx); err != nil {
		return nil, nil, fmt.Errorf("parse index.json: %w", err)
	}
	blob := func(d string) ([]byte, error) {
		b, ok := files["blobs/"+strings.Replace(d, ":", "/", 1)]
		if !ok {
			return nil, fmt.Errorf("image archive lacks blob %s", d)
		}
		return b, nil
	}
	var entries []dockerManifestEntry
	for _, d := range idx.Manifests {
		name := d.Annotations[containerdNameKey]
		if name == "" {
			name = d.Annotations["org.opencontainers.image.ref.name"]
		}
		if name == "" || !strings.Contains(name, ":") && !strings.Contains(name, "@") {
			continue // bare tag annotation without repository
		}
		m, err := resolveManifest(blob, d, platform, 0)
		if err != nil {
			return nil, nil, fmt.Errorf("%s: %w", name, err)
		}
		e := dockerManifestEntry{Config: "blobs/" + strings.Replace(m.Config.Digest, ":", "/", 1), RepoTags: []string{normalizeRef(name)}}
		for _, l := range m.Layers {
			e.Layers = append(e.Layers, "blobs/"+strings.Replace(l.Digest, ":", "/", 1))
		}
		entries = append(entries, e)
		configs[normalizeRef(name)] = ArchiveIDs{Manifest: d.Digest, Config: m.Config.Digest}
	}
	if len(entries) == 0 {
		return nil, nil, errors.New("image archive index.json names no images")
	}
	out, err := json.Marshal(entries)
	if err != nil {
		return nil, nil, err
	}
	return pick(configs, refs), out, nil
}

// resolveManifest walks nested indexes to the image manifest for platform.
func resolveManifest(blob func(string) ([]byte, error), d ociDescriptor, platform string, depth int) (ociIndex, error) {
	if depth > 4 {
		return ociIndex{}, errors.New("image index nested too deeply")
	}
	b, err := blob(d.Digest)
	if err != nil {
		return ociIndex{}, err
	}
	var m ociIndex
	if err := json.Unmarshal(b, &m); err != nil {
		return ociIndex{}, fmt.Errorf("parse %s: %w", d.Digest, err)
	}
	if m.Config != nil {
		return m, nil
	}
	var cands []ociDescriptor
	for _, c := range m.Manifests {
		if c.Platform == nil || c.Platform.OS == "unknown" {
			continue // attestations
		}
		p := c.Platform.OS + "/" + c.Platform.Architecture
		pv := p
		if c.Platform.Variant != "" {
			pv += "/" + c.Platform.Variant
		}
		if platform == "" || platform == p || platform == pv {
			cands = append(cands, c)
		}
	}
	if len(cands) != 1 {
		return ociIndex{}, fmt.Errorf("found %d manifests for platform %q", len(cands), platformOr(platform, "any"))
	}
	return resolveManifest(blob, cands[0], platform, depth+1)
}

// normalizeRef strips the implicit Docker Hub prefixes container adds.
func normalizeRef(r string) string {
	r = strings.TrimPrefix(r, "docker.io/library/")
	return strings.TrimPrefix(r, "docker.io/")
}

// qualifyRef is the fully qualified form Docker's containerd store registers:
// docker.io/library/x:t, docker.io/ns/x:t, or the input when it names a
// registry host (a first component with "." or ":", or localhost).
func qualifyRef(r string) string {
	r = normalizeRef(r)
	first, _, found := strings.Cut(r, "/")
	if found && (strings.ContainsAny(first, ".:") || first == "localhost") {
		return r
	}
	if !found {
		return "docker.io/library/" + r
	}
	return "docker.io/" + r
}

func path0(p string) string {
	p = strings.TrimSuffix(filepath.Base(p), ".json")
	return p
}

func pick(configs map[string]ArchiveIDs, refs []string) map[string]ArchiveIDs {
	out := map[string]ArchiveIDs{}
	for _, r := range refs {
		if c, ok := configs[normalizeRef(r)]; ok {
			out[r] = c
		}
	}
	return out
}
