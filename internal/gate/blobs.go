package gate

import (
	"archive/tar"
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/yoho-build/yoho/internal/deploy"
	"github.com/yoho-build/yoho/internal/release"
	"github.com/yoho-build/yoho/internal/remote"
	"github.com/yoho-build/yoho/internal/transport"
)

const (
	maxBlobDigests       = 1024
	maxPartialEntries    = 1024
	maxPartialMetaBytes  = 4 << 20
	maxPartialLayoutSize = 4 << 10
	maxLayersPerManifest = 256
)

// BlobStore provides read-only access to the Server's containerd content store
// so the Gate can reuse unchanged layers owned by an App Destination without
// exposing any other App's blobs.
type BlobStore interface {
	// Available reports whether layer-aware uploads can run on this Server.
	// When false, reason is a short machine code ("store" or "ctr").
	Available(ctx context.Context, host remote.Host) (ok bool, reason string)
	// ListDigests returns the set of sha256 digests currently in the content store.
	ListDigests(ctx context.Context) (map[string]bool, error)
	// ReadBlob returns up to maxBytes of a small metadata blob (index/manifest).
	ReadBlob(ctx context.Context, digest string, maxBytes int64) ([]byte, error)
	// CopyBlob streams the exact blob bytes for digest into w.
	CopyBlob(ctx context.Context, digest string, w io.Writer) (int64, error)
}

type containerdBlobStore struct {
	daemonJSON string // default /etc/docker/daemon.json
}

func (s containerdBlobStore) socketAndNamespace() (string, string) {
	sock := "/run/containerd/containerd.sock"
	ns := "moby"
	cfgPath := s.daemonJSON
	if cfgPath == "" {
		cfgPath = "/etc/docker/daemon.json"
	}
	if b, err := os.ReadFile(cfgPath); err == nil {
		var cfg struct {
			Containerd          string `json:"containerd"`
			ContainerdNamespace string `json:"containerd-namespace"`
		}
		if json.Unmarshal(b, &cfg) == nil {
			if cfg.Containerd != "" {
				sock = cfg.Containerd
			}
			if cfg.ContainerdNamespace != "" {
				ns = cfg.ContainerdNamespace
			}
		}
	}
	if _, err := os.Stat(sock); err != nil {
		const alt = "/var/run/docker/containerd/containerd.sock"
		if _, err2 := os.Stat(alt); err2 == nil {
			sock = alt
		}
	}
	return sock, ns
}

func (s containerdBlobStore) ctrCmd(ctx context.Context, args ...string) *exec.Cmd {
	sock, ns := s.socketAndNamespace()
	argv := append([]string{"--address", sock, "--namespace", ns}, args...)
	cmd := exec.CommandContext(ctx, "ctr", argv...)
	cmd.Env = []string{"PATH=" + remote.SafePath, "HOME=/root", "LANG=C"}
	return cmd
}

func (s containerdBlobStore) Available(ctx context.Context, host remote.Host) (bool, string) {
	ok, err := transport.ServerContainerdImageStore(ctx, host)
	if err != nil || !ok {
		return false, "store"
	}
	pctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	cmd := s.ctrCmd(pctx, "version")
	cmd.Stdout = io.Discard
	cmd.Stderr = io.Discard
	if err := cmd.Run(); err != nil {
		return false, "ctr"
	}
	return true, ""
}

func (s containerdBlobStore) ListDigests(ctx context.Context) (map[string]bool, error) {
	pctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	var stdout, stderr bytes.Buffer
	cmd := s.ctrCmd(pctx, "content", "ls", "-q")
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("ctr content ls: %w %s", err, strings.TrimSpace(stderr.String()))
	}
	out := map[string]bool{}
	for _, f := range strings.Fields(stdout.String()) {
		if transport.ValidSHA256Digest(f) {
			out[f] = true
		}
	}
	return out, nil
}

func (s containerdBlobStore) ReadBlob(ctx context.Context, digest string, maxBytes int64) ([]byte, error) {
	if !transport.ValidSHA256Digest(digest) {
		return nil, fmt.Errorf("invalid digest %q", digest)
	}
	pctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	cmd := s.ctrCmd(pctx, "content", "get", digest)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("ctr content get %s: %w", digest, err)
	}
	b, readErr := io.ReadAll(io.LimitReader(stdout, maxBytes+1))
	waitErr := cmd.Wait()
	if readErr != nil {
		return nil, fmt.Errorf("read blob %s: %w", digest, readErr)
	}
	if int64(len(b)) > maxBytes {
		return nil, fmt.Errorf("blob %s exceeds metadata limit (%d bytes)", digest, maxBytes)
	}
	if waitErr != nil {
		return nil, fmt.Errorf("ctr content get %s: %w %s", digest, waitErr, strings.TrimSpace(stderr.String()))
	}
	return b, nil
}

func (s containerdBlobStore) CopyBlob(ctx context.Context, digest string, w io.Writer) (int64, error) {
	if !transport.ValidSHA256Digest(digest) {
		return 0, fmt.Errorf("invalid digest %q", digest)
	}
	cmd := s.ctrCmd(ctx, "content", "get", digest)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return 0, err
	}
	if err := cmd.Start(); err != nil {
		return 0, fmt.Errorf("ctr content get %s: %w", digest, err)
	}
	n, copyErr := io.Copy(w, stdout)
	waitErr := cmd.Wait()
	if copyErr != nil {
		return n, fmt.Errorf("copy blob %s: %w", digest, copyErr)
	}
	if waitErr != nil {
		return n, fmt.Errorf("ctr content get %s: %w %s", digest, waitErr, strings.TrimSpace(stderr.String()))
	}
	return n, nil
}

func (c *call) blobStore() BlobStore {
	if c.o.BlobStore != nil {
		return c.o.BlobStore
	}
	return containerdBlobStore{}
}

// BlobsArgs asks the Gate which layer digests are already present in this App
// Destination's owned images on the Server.
type BlobsArgs struct {
	Digests []string `json:"digests"`
}

// BlobsResult lists the subset of requested digests available for reuse.
type BlobsResult struct {
	Present []string `json:"present"`
}

func blobsVerb(ctx context.Context, c *call) (any, error) {
	var a BlobsArgs
	if err := c.args(&a); err != nil {
		return nil, err
	}
	if len(a.Digests) > maxBlobDigests {
		return nil, invalid(fmt.Sprintf("too many digests (%d, max %d)", len(a.Digests), maxBlobDigests))
	}
	for _, d := range a.Digests {
		if !transport.ValidSHA256Digest(d) {
			return nil, invalid(fmt.Sprintf("invalid digest %q", d))
		}
	}
	s, err := c.settings()
	if err != nil {
		return nil, err
	}
	if ok, why := c.blobStore().Available(ctx, c.host); !ok {
		return nil, &remote.GateError{Code: "unsupported", Message: "layer upload unavailable (" + why + ")"}
	}
	owned, err := c.ownedBlobs(ctx, s)
	if err != nil {
		return nil, err
	}
	present := []string{}
	for _, d := range a.Digests {
		if _, ok := owned[d]; ok {
			present = append(present, d)
		}
	}
	slices.Sort(present)
	present = slices.Compact(present)
	c.audit["requested_blobs"] = len(a.Digests)
	c.audit["present_blobs"] = len(present)
	return BlobsResult{Present: present}, nil
}

type ociDoc struct {
	Manifests []ociDesc `json:"manifests"`
	Config    *ociDesc  `json:"config"`
	Layers    []ociDesc `json:"layers"`
}

type ociDesc struct {
	MediaType   string            `json:"mediaType,omitempty"`
	Digest      string            `json:"digest"`
	Size        int64             `json:"size,omitempty"`
	Annotations map[string]string `json:"annotations,omitempty"`
	Platform    *struct {
		OS string `json:"os"`
	} `json:"platform,omitempty"`
}

// ownedBlobs returns layer digest -> byte size strictly for images owned by
// this App Destination. No blob from any other App is ever returned or reused.
func (c *call) ownedBlobs(ctx context.Context, s *Settings) (map[string]int64, error) {
	store := c.blobStore()
	presentInStore, err := store.ListDigests(ctx)
	if err != nil {
		return nil, err
	}
	prefix := normalizeHost(imagePrefix(s, c.req.App, c.req.Destination))
	script := "docker images --no-trunc --filter " + remote.Quote("label="+deploy.LabelApp+"="+c.req.App) +
		" --filter " + remote.Quote("label="+deploy.LabelDestination+"="+c.req.Destination) +
		" --format '{{.Repository}}:{{.Tag}}|{{.ID}}'"
	out, err := c.host.Output(ctx, remote.Cmd{Script: script})
	if err != nil {
		return nil, fmt.Errorf("list owned images: %w", err)
	}
	idSet := map[string]bool{}
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		repoTag, id, ok := strings.Cut(line, "|")
		if !ok || !transport.ValidSHA256Digest(id) {
			continue
		}
		if strings.HasPrefix(normalizeHost(repoTag), prefix) {
			idSet[id] = true
		}
	}
	// Also include retained Releases' built image IDs (in case an image was
	// untagged but still retained on disk), checking ownership labels.
	if rels, rerr := deploy.ListReleases(ctx, c.host, c.req.App, c.req.Destination); rerr == nil {
		wantOwner := ownerLabels(c.req.App, c.req.Destination)
		for _, r := range rels {
			for _, svc := range r.Built {
				id := r.ImageIDs[svc]
				if !transport.ValidSHA256Digest(id) || idSet[id] {
					continue
				}
				exists, owner, ierr := c.imageInfo(ctx, id)
				if ierr == nil && exists && owner == wantOwner {
					idSet[id] = true
				}
			}
		}
	}

	owned := map[string]int64{}
	visited := map[string]bool{}
	var walk func(digest string, depth int)
	walk = func(digest string, depth int) {
		if depth > 4 || visited[digest] || !presentInStore[digest] {
			return
		}
		visited[digest] = true
		b, err := store.ReadBlob(ctx, digest, maxPartialMetaBytes)
		if err != nil {
			return
		}
		var doc ociDoc
		if json.Unmarshal(b, &doc) != nil {
			return
		}
		if doc.Config != nil {
			if !ownedConfig(ctx, store, presentInStore, doc.Config.Digest, c.req.App, c.req.Destination) {
				return
			}
			for _, l := range doc.Layers {
				if transport.ValidSHA256Digest(l.Digest) && l.Size > 0 && presentInStore[l.Digest] {
					owned[l.Digest] = l.Size
				}
			}
			return
		}
		for _, m := range doc.Manifests {
			if m.Platform != nil && m.Platform.OS == "unknown" {
				continue
			}
			if transport.ValidSHA256Digest(m.Digest) {
				walk(m.Digest, depth+1)
			}
		}
	}
	for id := range idSet {
		walk(id, 0)
	}
	return owned, nil
}

// configLabels returns the yoho.app and yoho.destination labels of an image
// config blob.
func configLabels(b []byte) (app, dest string, err error) {
	var cfg struct {
		Config struct {
			Labels map[string]string `json:"Labels"`
		} `json:"config"`
	}
	if err := json.Unmarshal(b, &cfg); err != nil {
		return "", "", err
	}
	return cfg.Config.Labels[deploy.LabelApp], cfg.Config.Labels[deploy.LabelDestination], nil
}

// ownedConfig reports whether the image config at digest carries exactly this
// App Destination's labels. An index can hold variants with different configs,
// so every manifest is checked, not just the image the label filter matched.
func ownedConfig(ctx context.Context, store BlobStore, present map[string]bool, digest, app, dest string) bool {
	if !transport.ValidSHA256Digest(digest) || !present[digest] {
		return false
	}
	b, err := store.ReadBlob(ctx, digest, maxPartialMetaBytes)
	if err != nil {
		return false
	}
	a, d, err := configLabels(b)
	return err == nil && a == app && d == dest
}

// loadPartialArchive receives a gzipped partial OCI Image Layout tar containing
// metadata plus missing layer blobs, verifies every digest and App-scoped layer
// reference under upload.lock, reconstructs a complete OCI layout stream with
// reused blobs fetched from containerd, and loads it via `docker load`.
func (c *call) loadPartialArchive(ctx context.Context, s *Settings, allowed map[string]bool) error {
	l := s.Limits.WithDefaults()
	store := c.blobStore()
	if ok, why := store.Available(ctx, c.host); !ok {
		return &remote.GateError{Code: "unsupported", Message: "layer upload unavailable (" + why + ")"}
	}
	access := release.AccessDir(c.req.App, c.req.Destination)
	lock, err := os.OpenFile(filepath.Join(access, "upload.lock"), os.O_RDWR|os.O_CREATE|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return fmt.Errorf("image upload: %w", err)
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		return &remote.GateError{Message: "another image upload for " + c.req.App + "/" + c.req.Destination + " is in progress", Hint: "wait for it to finish and deploy again", Code: "locked"}
	}
	if old, _ := filepath.Glob(filepath.Join(access, ".gate-upload-*")); len(old) > 0 {
		for _, o := range old {
			os.RemoveAll(o)
		}
	}
	dir, err := os.MkdirTemp(access, ".gate-upload-")
	if err != nil {
		return fmt.Errorf("image upload: %w", err)
	}
	defer os.RemoveAll(dir)

	partialPath := filepath.Join(dir, "partial.tar")
	f, err := os.OpenFile(partialPath, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	fmt.Fprintf(c.fw, "receiving image layers\n")
	n, err := receive(f, remote.GatePayload(c.payload), l.MaxUploadBytes, time.Duration(l.UploadTimeoutSeconds)*time.Second)
	c.audit["archive_bytes"] = n
	if err != nil {
		return err
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return err
	}

	blobDir := filepath.Join(dir, "blobs", "sha256")
	if err := os.MkdirAll(blobDir, 0o700); err != nil {
		return err
	}

	// Stream-parse and verify every uploaded entry; refuse unexpected paths,
	// links, duplicates, oversize streams, and SHA-256 mismatches.
	br := bufio.NewReader(f)
	var r io.Reader = br
	if magic, _ := br.Peek(2); len(magic) == 2 && magic[0] == 0x1f && magic[1] == 0x8b {
		gz, err := gzip.NewReader(br)
		if err != nil {
			return invalid("image archive: " + err.Error())
		}
		defer gz.Close()
		r = gz
	}
	if l.MaxUploadBytes > 0 {
		r = &limitReader{r: r, n: l.MaxUploadBytes}
	}

	var layoutBytes, indexBytes []byte
	var declared int64             // logical blob bytes; sparse entries skip limitReader
	uploaded := map[string]int64{} // "sha256:<hex>" -> verified size
	seen := map[string]bool{}
	entries := 0
	tr := tar.NewReader(r)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			if errors.Is(err, ErrArchiveTooLarge) {
				return tooLarge(l.MaxUploadBytes)
			}
			return invalid("read image archive: " + err.Error())
		}
		entries++
		if entries > maxPartialEntries {
			return invalid(fmt.Sprintf("image archive has too many entries (max %d)", maxPartialEntries))
		}
		name := strings.TrimSuffix(hdr.Name, "/")
		if !canonicalName(name) {
			return invalid(fmt.Sprintf("image archive: entry %q is not a plain relative path", hdr.Name))
		}
		if seen[name] {
			return invalid(fmt.Sprintf("image archive: entry %q appears twice", name))
		}
		seen[name] = true
		switch hdr.Typeflag {
		case tar.TypeReg, tar.TypeRegA:
		case tar.TypeDir:
			continue
		default:
			return invalid(fmt.Sprintf("image archive: entry %q is a link or special file; only regular files and directories are allowed", name))
		}
		switch {
		case name == "oci-layout":
			if hdr.Size > maxPartialLayoutSize {
				return invalid("image archive: oci-layout is too large")
			}
			b, err := io.ReadAll(tr)
			if err != nil {
				if errors.Is(err, ErrArchiveTooLarge) {
					return tooLarge(l.MaxUploadBytes)
				}
				return invalid("read oci-layout: " + err.Error())
			}
			var lay struct {
				Version string `json:"imageLayoutVersion"`
			}
			if json.Unmarshal(b, &lay) != nil || lay.Version != "1.0.0" {
				return invalid("image archive: invalid oci-layout")
			}
			layoutBytes = b
		case name == "index.json":
			if hdr.Size > maxPartialMetaBytes {
				return invalid("image archive: index.json is too large")
			}
			b, err := io.ReadAll(tr)
			if err != nil {
				if errors.Is(err, ErrArchiveTooLarge) {
					return tooLarge(l.MaxUploadBytes)
				}
				return invalid("read index.json: " + err.Error())
			}
			indexBytes = b
		case strings.HasPrefix(name, "blobs/sha256/"):
			hexDigest := strings.TrimPrefix(name, "blobs/sha256/")
			digest := "sha256:" + hexDigest
			if !transport.ValidSHA256Digest(digest) {
				return invalid(fmt.Sprintf("image archive: invalid blob path %q", name))
			}
			if hdr.Size < 0 || (l.MaxUploadBytes > 0 && hdr.Size > l.MaxUploadBytes-declared) {
				return tooLarge(l.MaxUploadBytes)
			}
			declared += hdr.Size
			bf, err := os.OpenFile(filepath.Join(blobDir, hexDigest), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
			if err != nil {
				return err
			}
			h := sha256.New()
			written, copyErr := io.Copy(io.MultiWriter(bf, h), tr)
			closeErr := bf.Close()
			if copyErr != nil {
				if errors.Is(copyErr, ErrArchiveTooLarge) {
					return tooLarge(l.MaxUploadBytes)
				}
				return invalid("read blob " + digest + ": " + copyErr.Error())
			}
			if closeErr != nil {
				return closeErr
			}
			actual := hex.EncodeToString(h.Sum(nil))
			if actual != hexDigest {
				return invalid(fmt.Sprintf("image archive: blob %s digest mismatch (got sha256:%s)", digest, actual))
			}
			uploaded[digest] = written
		default:
			return invalid(fmt.Sprintf("image archive: unexpected entry %q in partial OCI layout", name))
		}
	}

	if len(layoutBytes) == 0 || len(indexBytes) == 0 {
		return invalid("image archive: partial OCI layout requires oci-layout and index.json")
	}
	// Validate the normalized index Docker loads, not the uploaded bytes: a
	// re-serialized index can resolve duplicate or differently cased keys to
	// other entries.
	indexBytes, err = transport.RewriteIndexNames(indexBytes)
	if err != nil {
		return invalid(err.Error())
	}
	tags, err := metadataTags("index.json", indexBytes)
	if err != nil {
		return invalid(err.Error())
	}
	if len(tags) == 0 {
		return invalid("image archive: index.json names no images")
	}
	for _, t := range tags {
		nt := NormalizeRef(t)
		if !allowed[nt] {
			return denied("the image archive names "+nt+", which is not an image built for this deploy", "")
		}
	}
	var rootIdx ociDoc
	if err := json.Unmarshal(indexBytes, &rootIdx); err != nil {
		return invalid("image archive index.json: " + err.Error())
	}
	if len(rootIdx.Manifests) == 0 {
		return invalid("image archive index.json has no manifests")
	}
	for _, m := range rootIdx.Manifests {
		if m.Annotations["io.containerd.image.name"] == "" && m.Annotations["org.opencontainers.image.ref.name"] == "" {
			return invalid("image archive index.json contains an untagged manifest")
		}
	}

	// Re-check owned blobs under upload.lock before trusting any omitted layer.
	owned, err := c.ownedBlobs(ctx, s)
	if err != nil {
		return err
	}

	readUploadedMeta := func(digest string) ([]byte, error) {
		sz, ok := uploaded[digest]
		if !ok {
			return nil, invalid("image archive missing metadata blob " + digest)
		}
		if sz > maxPartialMetaBytes {
			return nil, invalid("image archive metadata blob " + digest + " is too large")
		}
		return os.ReadFile(filepath.Join(blobDir, strings.TrimPrefix(digest, "sha256:")))
	}

	referenced := map[string]bool{}
	var refOrder []string
	markRef := func(d string) {
		if !referenced[d] {
			referenced[d] = true
			refOrder = append(refOrder, d)
		}
	}
	reused := map[string]int64{}
	walked := map[string]bool{}     // descriptors walked
	checkedCfg := map[string]bool{} // configs whose labels were checked

	var walkDesc func(desc ociDesc, depth int) error
	walkDesc = func(desc ociDesc, depth int) error {
		if depth > 4 {
			return invalid("image archive index nested too deeply")
		}
		if !transport.ValidSHA256Digest(desc.Digest) {
			return invalid(fmt.Sprintf("image archive: invalid descriptor digest %q", desc.Digest))
		}
		if sz, ok := uploaded[desc.Digest]; ok && desc.Size > 0 && sz != desc.Size {
			return invalid(fmt.Sprintf("image archive: metadata blob %s size mismatch", desc.Digest))
		}
		// Same digest, same bytes: walking a repeated reference again only
		// multiplies work across nested indexes.
		if walked[desc.Digest] {
			return nil
		}
		walked[desc.Digest] = true
		b, err := readUploadedMeta(desc.Digest)
		if err != nil {
			return err
		}
		markRef(desc.Digest)

		var doc ociDoc
		if err := json.Unmarshal(b, &doc); err != nil {
			return invalid("image archive parse " + desc.Digest + ": " + err.Error())
		}
		// Docker picks manifest or index by mediaType, the Gate by shape: a
		// blob that is both could load children the Gate never checked.
		if len(doc.Manifests) > 0 && (doc.Config != nil || len(doc.Layers) > 0) {
			return invalid("image archive: blob " + desc.Digest + " is both an image manifest and an index")
		}
		if doc.Config != nil {
			if !transport.ValidSHA256Digest(doc.Config.Digest) {
				return invalid(fmt.Sprintf("image archive: invalid config digest %q", doc.Config.Digest))
			}
			if sz, ok := uploaded[doc.Config.Digest]; ok && doc.Config.Size > 0 && sz != doc.Config.Size {
				return invalid(fmt.Sprintf("image archive: config blob %s size mismatch", doc.Config.Digest))
			}
			// Check ownership labels on uploaded image configs (once per
			// digest): refuse configs claiming another App Destination.
			if !checkedCfg[doc.Config.Digest] {
				checkedCfg[doc.Config.Digest] = true
				cfgBytes, err := readUploadedMeta(doc.Config.Digest)
				if err != nil {
					return err
				}
				appLbl, destLbl, err := configLabels(cfgBytes)
				if err != nil {
					return invalid("image archive parse config " + doc.Config.Digest + ": " + err.Error())
				}
				if appLbl != "" && appLbl != c.req.App {
					return denied(fmt.Sprintf("image config claims %s=%s (expected %s)", deploy.LabelApp, appLbl, c.req.App), "")
				}
				if destLbl != "" && destLbl != c.req.Destination {
					return denied(fmt.Sprintf("image config claims %s=%s (expected %s)", deploy.LabelDestination, destLbl, c.req.Destination), "")
				}
			}
			markRef(doc.Config.Digest)

			if len(doc.Layers) > maxLayersPerManifest {
				return invalid(fmt.Sprintf("image archive: manifest %s has too many layers (%d)", desc.Digest, len(doc.Layers)))
			}
			for _, layer := range doc.Layers {
				if !transport.ValidSHA256Digest(layer.Digest) {
					return invalid(fmt.Sprintf("image archive: invalid layer digest %q", layer.Digest))
				}
				if sz, ok := uploaded[layer.Digest]; ok {
					if layer.Size > 0 && sz != layer.Size {
						return invalid(fmt.Sprintf("image archive: layer %s size mismatch", layer.Digest))
					}
					markRef(layer.Digest)
					continue
				}
				if sz, ok := owned[layer.Digest]; ok {
					if layer.Size > 0 && sz != layer.Size {
						return invalid(fmt.Sprintf("image archive: reused layer %s size mismatch", layer.Digest))
					}
					markRef(layer.Digest)
					reused[layer.Digest] = sz
					continue
				}
				return &remote.GateError{
					Code:    "missing-blobs",
					Message: "missing layer blob " + layer.Digest,
					Hint:    "deploy again; the image cache may have been pruned",
				}
			}
			return nil
		}
		if len(doc.Manifests) == 0 {
			return invalid("image archive: blob " + desc.Digest + " is neither an image manifest nor an index")
		}
		for _, child := range doc.Manifests {
			if err := walkDesc(child, depth+1); err != nil {
				return err
			}
		}
		return nil
	}

	for _, desc := range rootIdx.Manifests {
		if err := walkDesc(desc, 0); err != nil {
			return err
		}
	}
	// Reject stray unreferenced uploaded blobs.
	for d := range uploaded {
		if !referenced[d] {
			return invalid("image archive contains unreferenced blob " + d)
		}
	}

	// Bound total unique reconstructed image size (uploaded + reused) by MaxUploadBytes.
	var totalBytes int64
	for _, d := range refOrder {
		if sz, ok := uploaded[d]; ok {
			totalBytes += sz
		} else {
			totalBytes += reused[d]
		}
		if l.MaxUploadBytes > 0 && totalBytes > l.MaxUploadBytes {
			return tooLarge(l.MaxUploadBytes)
		}
	}
	c.audit["reused_blobs"] = len(reused)

	fmt.Fprintf(c.fw, "loading %d image(s) (%d reused layer(s))\n", len(tags), len(reused))
	lctx, cancel := context.WithCancel(ctx)
	defer cancel()
	pr, pw := io.Pipe()
	writeErr := make(chan error, 1)
	go func() {
		err := func() error {
			tw := tar.NewWriter(pw)
			writeBuf := func(name string, b []byte) error {
				if err := tw.WriteHeader(&tar.Header{
					Name:     name,
					Mode:     0o644,
					Size:     int64(len(b)),
					Typeflag: tar.TypeReg,
				}); err != nil {
					return err
				}
				_, err := tw.Write(b)
				return err
			}
			if err := writeBuf("oci-layout", layoutBytes); err != nil {
				return err
			}
			if err := writeBuf("index.json", indexBytes); err != nil {
				return err
			}
			for _, digest := range refOrder {
				hexDigest := strings.TrimPrefix(digest, "sha256:")
				tarName := "blobs/sha256/" + hexDigest
				if sz, ok := uploaded[digest]; ok {
					if err := tw.WriteHeader(&tar.Header{
						Name:     tarName,
						Mode:     0o644,
						Size:     sz,
						Typeflag: tar.TypeReg,
					}); err != nil {
						return err
					}
					bf, err := os.Open(filepath.Join(blobDir, hexDigest))
					if err != nil {
						return err
					}
					_, cerr := io.Copy(tw, bf)
					bf.Close()
					if cerr != nil {
						return cerr
					}
					continue
				}
				sz := reused[digest]
				if err := tw.WriteHeader(&tar.Header{
					Name:     tarName,
					Mode:     0o644,
					Size:     sz,
					Typeflag: tar.TypeReg,
				}); err != nil {
					return err
				}
				copied, cerr := store.CopyBlob(lctx, digest, tw)
				if cerr != nil {
					return cerr
				}
				if copied != sz {
					return fmt.Errorf("reused blob %s size changed (%d != %d)", digest, copied, sz)
				}
			}
			return tw.Close()
		}()
		pw.CloseWithError(err)
		writeErr <- err
	}()

	runErr := c.host.Run(lctx, remote.Cmd{Script: transport.LoadScript, Stdin: pr, Stdout: io.Discard})
	pr.CloseWithError(errors.New("docker load ended"))
	if runErr != nil {
		cancel()
		werr := <-writeErr
		if werr != nil {
			return fmt.Errorf("load reconstructed images: %w (%v)", runErr, werr)
		}
		return runErr
	}
	return <-writeErr
}
