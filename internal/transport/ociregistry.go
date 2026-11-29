package transport

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

// ociRegistry is an ephemeral, read-only OCI Distribution v2 HTTP server on
// 127.0.0.1:0 backed directly by an indexed OCI layout tar on disk. Docker on
// the Server pulls through an SSH reverse tunnel and skips any layer digest it
// already has in its local store (containerd or classic overlay2).
type ociRegistry struct {
	srv   *http.Server
	ln    net.Listener
	token string
	src   io.ReaderAt
	arc   *OCIArchive
	imgs  []OCIImage
	// allowed[imgIdx][digest] = true for config and layer digests of imgs[imgIdx].
	allowed []map[string]bool
	bytes   atomic.Int64
}

func startOCIRegistry(src io.ReaderAt, arc *OCIArchive, refs []string) (*ociRegistry, error) {
	var tokBytes [16]byte
	if _, err := rand.Read(tokBytes[:]); err != nil {
		return nil, fmt.Errorf("registry token: %w", err)
	}
	imgs := make([]OCIImage, 0, len(refs))
	allowed := make([]map[string]bool, 0, len(refs))
	for _, ref := range refs {
		im, ok := arc.Images[normalizeRef(ref)]
		if !ok {
			return nil, fmt.Errorf("image %s missing from indexed archive", ref)
		}
		allow := map[string]bool{im.ConfigDigest: true}
		for _, l := range im.Layers {
			allow[l.Digest] = true
		}
		imgs = append(imgs, im)
		allowed = append(allowed, allow)
	}
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return nil, fmt.Errorf("listen local OCI registry: %w", err)
	}
	reg := &ociRegistry{
		ln:      ln,
		token:   hex.EncodeToString(tokBytes[:]),
		src:     src,
		arc:     arc,
		imgs:    imgs,
		allowed: allowed,
	}
	reg.srv = &http.Server{
		Handler:           reg,
		ReadHeaderTimeout: 10 * time.Second,
	}
	go func() {
		_ = reg.srv.Serve(ln)
	}()
	return reg, nil
}

func (r *ociRegistry) Addr() string { return r.ln.Addr().String() }

// PullRef returns the ephemeral pull reference for image index i via remotePort.
func (r *ociRegistry) PullRef(remotePort, i int) string {
	return fmt.Sprintf("127.0.0.1:%d/%s/img-%d:yoho", remotePort, r.token, i)
}

func (r *ociRegistry) BytesSent() int64 { return r.bytes.Load() }

func (r *ociRegistry) Close() error {
	return r.srv.Close()
}

func (r *ociRegistry) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	if req.Method != http.MethodGet && req.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	w.Header().Set("Docker-Distribution-Api-Version", "registry/2.0")
	if req.URL.Path == "/v2/" || req.URL.Path == "/v2" {
		w.WriteHeader(http.StatusOK)
		return
	}
	rest, ok := strings.CutPrefix(req.URL.Path, "/v2/"+r.token+"/")
	if !ok {
		http.NotFound(w, req)
		return
	}
	// Expected: img-<i>/manifests/<ref> or img-<i>/blobs/<digest>
	parts := strings.Split(rest, "/")
	if len(parts) != 3 {
		http.NotFound(w, req)
		return
	}
	idxStr, ok := strings.CutPrefix(parts[0], "img-")
	if !ok {
		http.NotFound(w, req)
		return
	}
	idx, err := strconv.Atoi(idxStr)
	if err != nil || idx < 0 || idx >= len(r.imgs) {
		http.NotFound(w, req)
		return
	}
	im := r.imgs[idx]
	switch parts[1] {
	case "manifests":
		ref := parts[2]
		if ref != "yoho" && ref != im.ManifestDigest {
			http.NotFound(w, req)
			return
		}
		w.Header().Set("Content-Type", im.ManifestMediaType)
		w.Header().Set("Docker-Content-Digest", im.ManifestDigest)
		w.Header().Set("Content-Length", strconv.Itoa(len(im.ManifestBytes)))
		w.WriteHeader(http.StatusOK)
		if req.Method == http.MethodGet {
			n, _ := w.Write(im.ManifestBytes)
			r.bytes.Add(int64(n))
		}
	case "blobs":
		digest := parts[2]
		if !r.allowed[idx][digest] {
			http.NotFound(w, req)
			return
		}
		loc, ok := r.arc.Blobs[digest]
		if !ok {
			http.NotFound(w, req)
			return
		}
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Docker-Content-Digest", digest)
		w.Header().Set("Content-Length", strconv.FormatInt(loc.Size, 10))
		w.WriteHeader(http.StatusOK)
		if req.Method == http.MethodGet {
			sr := io.NewSectionReader(r.src, loc.Offset, loc.Size)
			n, err := io.Copy(w, sr)
			r.bytes.Add(n)
			if err != nil && !errors.Is(err, net.ErrClosed) {
				return
			}
		}
	default:
		http.NotFound(w, req)
	}
}
