package transport

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"testing"

	"github.com/yoho-build/yoho/internal/remote"
)

func sha256Digest(b []byte) string {
	sum := sha256.Sum256(b)
	return "sha256:" + hex.EncodeToString(sum[:])
}

// buildRealOCIArchive constructs a valid OCI Image Layout tar with real SHA-256
// digests, optional nested platform index + attestation, and multiple images.
type testOCIImageSpec struct {
	Ref    string
	Layers [][]byte
	Nested bool
}

func buildRealOCIArchive(t *testing.T, specs []testOCIImageSpec) ([]byte, map[string]string, [][]string) {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	written := map[string]bool{}
	blobs := map[string]string{}
	add := func(name string, body []byte) {
		if written[name] {
			return
		}
		written[name] = true
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o644, Size: int64(len(body)), Typeflag: tar.TypeReg}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write(body); err != nil {
			t.Fatal(err)
		}
	}
	addBlob := func(body []byte) string {
		d := sha256Digest(body)
		blobs[d] = string(body)
		add("./blobs/sha256/"+strings.TrimPrefix(d, "sha256:"), body)
		return d
	}

	add("./oci-layout", []byte(`{"imageLayoutVersion":"1.0.0"}`))
	var rootManifests []map[string]any
	layerDigestsPerImg := make([][]string, len(specs))
	for i, sp := range specs {
		cfgBytes := []byte(fmt.Sprintf(`{"architecture":"amd64","os":"linux","config":{"Labels":{"yoho.app":"shop","yoho.destination":"production"}},"rootfs":{"type":"layers","diff_ids":[%q]}}`, "sha256:"+strings.Repeat("1", 64)))
		cfgDig := addBlob(cfgBytes)
		var layerDescs []map[string]any
		for _, lb := range sp.Layers {
			ld := addBlob(lb)
			layerDigestsPerImg[i] = append(layerDigestsPerImg[i], ld)
			layerDescs = append(layerDescs, map[string]any{
				"mediaType": "application/vnd.oci.image.layer.v1.tar+gzip",
				"digest":    ld,
				"size":      len(lb),
			})
		}
		manBytes, _ := json.Marshal(map[string]any{
			"schemaVersion": 2,
			"mediaType":     "application/vnd.oci.image.manifest.v1+json",
			"config":        map[string]any{"mediaType": "application/vnd.oci.image.config.v1+json", "digest": cfgDig, "size": len(cfgBytes)},
			"layers":        layerDescs,
		})
		manDig := addBlob(manBytes)
		topDig := manDig
		topMT := "application/vnd.oci.image.manifest.v1+json"
		topSize := len(manBytes)
		if sp.Nested {
			attBytes := []byte(`{"schemaVersion":2,"config":{"digest":"` + cfgDig + `"},"layers":[]}`)
			attDig := addBlob(attBytes)
			idxBytes, _ := json.Marshal(map[string]any{
				"schemaVersion": 2,
				"mediaType":     "application/vnd.oci.image.index.v1+json",
				"manifests": []map[string]any{
					{"mediaType": topMT, "digest": manDig, "size": len(manBytes), "platform": map[string]string{"os": "linux", "architecture": "amd64"}},
					{"mediaType": topMT, "digest": attDig, "size": len(attBytes), "platform": map[string]string{"os": "unknown", "architecture": "unknown"}},
				},
			})
			topDig = addBlob(idxBytes)
			topMT = "application/vnd.oci.image.index.v1+json"
			topSize = len(idxBytes)
		}
		rootManifests = append(rootManifests, map[string]any{
			"mediaType": topMT,
			"digest":    topDig,
			"size":      topSize,
			"annotations": map[string]string{
				"io.containerd.image.name":          sp.Ref,
				"org.opencontainers.image.ref.name": sp.Ref,
			},
		})
	}
	idxBytes, _ := json.Marshal(map[string]any{"schemaVersion": 2, "manifests": rootManifests})
	add("./index.json", idxBytes)
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes(), blobs, layerDigestsPerImg
}

func TestIndexOCIArchiveAndPartialWrite(t *testing.T) {
	baseLayer := bytes.Repeat([]byte("B"), 4096)
	appLayer1 := []byte("app-layer-v1")
	appLayer2 := []byte("worker-layer-v1")
	raw, _, layers := buildRealOCIArchive(t, []testOCIImageSpec{
		{Ref: "yoho/shop-production-web:v1", Layers: [][]byte{baseLayer, appLayer1}, Nested: true},
		{Ref: "yoho/shop-production-worker:v1", Layers: [][]byte{baseLayer, appLayer2}, Nested: false},
	})

	arc, err := IndexOCIArchive(bytes.NewReader(raw), "linux/amd64", []string{"yoho/shop-production-web:v1", "yoho/shop-production-worker:v1"})
	if err != nil {
		t.Fatal(err)
	}
	if len(arc.LayerDigests) != 3 {
		t.Fatalf("expected 3 deduplicated layers, got %d: %v", len(arc.LayerDigests), arc.LayerDigests)
	}
	baseDigest := layers[0][0]
	var partial bytes.Buffer
	if err := WritePartialOCIArchive(&partial, bytes.NewReader(raw), arc, []string{baseDigest}, true); err != nil {
		t.Fatal(err)
	}
	if partial.Len() >= len(raw)/2 {
		t.Fatalf("partial archive (%d bytes) did not omit base layer (full %d bytes)", partial.Len(), len(raw))
	}
	gz, err := gzip.NewReader(&partial)
	if err != nil {
		t.Fatal(err)
	}
	defer gz.Close()
	tr := tar.NewReader(gz)
	entries := map[string][]byte{}
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		if strings.HasPrefix(h.Name, "./") {
			t.Fatalf("non-canonical tar path: %q", h.Name)
		}
		b, _ := io.ReadAll(tr)
		entries[h.Name] = b
	}
	if _, ok := entries["blobs/sha256/"+strings.TrimPrefix(baseDigest, "sha256:")]; ok {
		t.Fatal("present base layer was included in partial archive")
	}
	if got := string(entries["blobs/sha256/"+strings.TrimPrefix(layers[0][1], "sha256:")]); got != string(appLayer1) {
		t.Fatalf("missing web layer mismatch: %q", got)
	}
	if !strings.Contains(string(entries["index.json"]), `"io.containerd.image.name":"docker.io/yoho/shop-production-web:v1"`) {
		t.Fatalf("index.json not normalized: %s", entries["index.json"])
	}

	// Legacy non-OCI tar returns ErrNotOCILayout.
	var legacy bytes.Buffer
	ltw := tar.NewWriter(&legacy)
	_ = ltw.WriteHeader(&tar.Header{Name: "manifest.json", Mode: 0o644, Size: 2, Typeflag: tar.TypeReg})
	_, _ = ltw.Write([]byte("[]"))
	_ = ltw.Close()
	if _, err := IndexOCIArchive(bytes.NewReader(legacy.Bytes()), "linux/amd64", nil); !errors.Is(err, ErrNotOCILayout) {
		t.Fatalf("expected ErrNotOCILayout, got %v", err)
	}
}

func TestOCIRegistryEndpointsAndByteCounting(t *testing.T) {
	baseLayer := bytes.Repeat([]byte("A"), 8192)
	deltaLayer := []byte("delta-only")
	raw, _, layers := buildRealOCIArchive(t, []testOCIImageSpec{
		{Ref: "yoho/shop-production-web:v2", Layers: [][]byte{baseLayer, deltaLayer}, Nested: true},
	})
	arc, err := IndexOCIArchive(bytes.NewReader(raw), "linux/amd64", []string{"yoho/shop-production-web:v2"})
	if err != nil {
		t.Fatal(err)
	}
	reg, err := startOCIRegistry(bytes.NewReader(raw), arc, []string{"yoho/shop-production-web:v2"})
	if err != nil {
		t.Fatal(err)
	}
	defer reg.Close()

	baseURL := "http://" + reg.Addr()
	// /v2/ ping
	resp, err := http.Get(baseURL + "/v2/")
	if err != nil || resp.StatusCode != 200 || resp.Header.Get("Docker-Distribution-Api-Version") != "registry/2.0" {
		t.Fatalf("ping failed: %v %v", resp, err)
	}
	resp.Body.Close()

	// Wrong method -> 405
	resp, err = http.Post(baseURL+"/v2/", "application/json", nil)
	if err != nil || resp.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("POST status: %v %v", resp, err)
	}
	resp.Body.Close()

	// Wrong token -> 404
	resp, err = http.Get(baseURL + "/v2/wrongtoken/img-0/manifests/yoho")
	if err != nil || resp.StatusCode != http.StatusNotFound {
		t.Fatalf("wrong token status: %v %v", resp, err)
	}
	resp.Body.Close()

	// Valid manifest GET + HEAD
	manURL := fmt.Sprintf("%s/v2/%s/img-0/manifests/yoho", baseURL, reg.token)
	resp, err = http.Head(manURL)
	if err != nil || resp.StatusCode != 200 || resp.Header.Get("Docker-Content-Digest") == "" {
		t.Fatalf("manifest HEAD: %v %v", resp, err)
	}
	resp.Body.Close()
	if reg.BytesSent() != 0 {
		t.Fatalf("HEAD counted bytes: %d", reg.BytesSent())
	}

	resp, err = http.Get(manURL)
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("manifest GET: %v %v", resp, err)
	}
	manBody, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if sha256Digest(manBody) != resp.Header.Get("Docker-Content-Digest") {
		t.Fatalf("manifest digest mismatch")
	}

	// Fetch only the delta layer (simulating Docker skipping cached base layer).
	deltaDig := layers[0][1]
	resp, err = http.Get(fmt.Sprintf("%s/v2/%s/img-0/blobs/%s", baseURL, reg.token, deltaDig))
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("delta blob GET: %v %v", resp, err)
	}
	gotDelta, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if string(gotDelta) != string(deltaLayer) {
		t.Fatalf("delta body %q", gotDelta)
	}

	// Unreferenced digest -> 404
	resp, err = http.Get(fmt.Sprintf("%s/v2/%s/img-0/blobs/sha256:%s", baseURL, reg.token, strings.Repeat("0", 64)))
	if err != nil || resp.StatusCode != http.StatusNotFound {
		t.Fatalf("unknown blob status: %v %v", resp, err)
	}
	resp.Body.Close()

	wantBytes := int64(len(manBody) + len(deltaLayer))
	if reg.BytesSent() != wantBytes {
		t.Fatalf("BytesSent=%d want %d", reg.BytesSent(), wantBytes)
	}
}

type forwardHost struct {
	*fakeHost
	fwdErr    error
	pullErr   error
	pullFunc  func(script string) error
	canceled  int
	fwdCalled int
}

func (f *forwardHost) ForwardRemote(_ context.Context, localAddr string) (int, func(), error) {
	f.fwdCalled++
	if f.fwdErr != nil {
		return 0, nil, f.fwdErr
	}
	_, portStr, _ := strings.Cut(localAddr, ":")
	var port int
	fmt.Sscanf(portStr, "%d", &port)
	return port, func() { f.canceled++ }, nil
}

func (f *forwardHost) Run(ctx context.Context, cmd remote.Cmd) error {
	if strings.Contains(cmd.Script, "docker pull -q ") {
		f.scripts = append(f.scripts, cmd.Script)
		if f.pullErr != nil {
			return f.pullErr
		}
		if f.pullFunc != nil {
			return f.pullFunc(cmd.Script)
		}
		return nil
	}
	return f.fakeHost.Run(ctx, cmd)
}

func TestContainerLayerPullAndFallbacks(t *testing.T) {
	img := "yoho/app-web:v2"
	baseLayer := bytes.Repeat([]byte("Z"), 64*1024)
	deltaLayer := bytes.Repeat([]byte("D"), 1024)
	raw, _, layers := buildRealOCIArchive(t, []testOCIImageSpec{
		{Ref: img, Layers: [][]byte{baseLayer, deltaLayer}, Nested: true},
	})

	// 1. Happy path: warm pull skips baseLayer and fetches only manifest + deltaLayer.
	f := &containerLocal{archive: raw}
	h := &forwardHost{fakeHost: &fakeHost{name: "srv"}}
	h.pullFunc = func(script string) error {
		// Extract the 127.0.0.1:<port>/<token>/img-0:yoho ref and simulate docker pull
		// fetching only the manifest and delta layer.
		i := strings.Index(script, "127.0.0.1:")
		if i < 0 {
			return errors.New("missing pull ref")
		}
		end := strings.IndexByte(script[i:], '\'')
		ref := script[i : i+end]
		hostPort, rest, _ := strings.Cut(ref, "/")
		repo, tag, _ := strings.Cut(rest, ":")
		for _, u := range []string{
			fmt.Sprintf("http://%s/v2/", hostPort),
			fmt.Sprintf("http://%s/v2/%s/manifests/%s", hostPort, repo, tag),
			fmt.Sprintf("http://%s/v2/%s/blobs/%s", hostPort, repo, layers[0][1]),
		} {
			resp, err := http.Get(u)
			if err != nil {
				return err
			}
			_, _ = io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
			if resp.StatusCode != 200 {
				return fmt.Errorf("%s -> %d", u, resp.StatusCode)
			}
		}
		return nil
	}
	var decisions []Decision
	res, err := Push(context.Background(), PushOptions{
		Images: []string{img}, Hosts: []remote.Host{h},
		Platform: "linux/amd64", Engine: EngineContainer, Exec: f.exec,
		OnDecision: func(_ string, d Decision) { decisions = append(decisions, d) },
	})
	if err != nil {
		t.Fatal(err)
	}
	if res[0].Method != MethodLayers || res[0].Bytes <= 0 || res[0].Bytes >= int64(2*len(deltaLayer)) {
		t.Fatalf("warm layer pull result: %+v (delta=%d)", res[0], len(deltaLayer))
	}
	if h.canceled != 1 {
		t.Fatalf("reverse forward not canceled: %d", h.canceled)
	}
	if len(decisions) != 1 || decisions[0].Mode != MethodLayers {
		t.Fatalf("decisions: %+v", decisions)
	}
	// Verify container image save ran exactly once.
	saveCount := 0
	for _, c := range f.calls {
		if len(c) >= 3 && c[0] == "container" && c[1] == "image" && c[2] == "save" {
			saveCount++
		}
	}
	if saveCount != 1 {
		t.Fatalf("saveCount=%d want 1", saveCount)
	}

	// 2. Fallback on forwarding failure reuses the same saved tar (saveCount == 1).
	for _, tc := range []struct {
		name    string
		fwdErr  error
		pullErr error
		wantKey string
	}{
		{"forward error", errors.New("AllowTcpForwarding no"), nil, "container-forward"},
		{"pull error", nil, errors.New("proxy blocked loopback"), "container-pull"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f2 := &containerLocal{archive: raw}
			h2 := &forwardHost{fakeHost: &fakeHost{name: "srv"}, fwdErr: tc.fwdErr, pullErr: tc.pullErr}
			var decs []Decision
			res, err := Push(context.Background(), PushOptions{
				Images: []string{img}, Hosts: []remote.Host{h2},
				Platform: "linux/amd64", Engine: EngineContainer, Exec: f2.exec,
				OnDecision: func(_ string, d Decision) { decs = append(decs, d) },
			})
			if err != nil {
				t.Fatal(err)
			}
			if res[0].Method != MethodLoad || res[0].Bytes == 0 {
				t.Fatalf("expected fallback to load, got %+v", res[0])
			}
			if len(decs) != 1 || decs[0] != Fallback(tc.wantKey) {
				t.Fatalf("decisions=%+v want %+v", decs, Fallback(tc.wantKey))
			}
			saves := 0
			for _, c := range f2.calls {
				if len(c) >= 3 && c[0] == "container" && c[1] == "image" && c[2] == "save" {
					saves++
				}
			}
			if saves != 1 {
				t.Fatalf("fallback ran container image save %d times (want 1)", saves)
			}
		})
	}

	// 3. Explicit Mode: MethodLoad skips reverse forwarding.
	f3 := &containerLocal{archive: raw}
	h3 := &forwardHost{fakeHost: &fakeHost{name: "srv"}}
	res, err = Push(context.Background(), PushOptions{
		Images: []string{img}, Hosts: []remote.Host{h3}, Mode: MethodLoad,
		Platform: "linux/amd64", Engine: EngineContainer, Exec: f3.exec,
	})
	if err != nil {
		t.Fatal(err)
	}
	if res[0].Method != MethodLoad || h3.fwdCalled != 0 {
		t.Fatalf("explicit load called forward (%d) or wrong method (%s)", h3.fwdCalled, res[0].Method)
	}
	// Keep os referenced if needed for temp checks.
	_ = os.ErrNotExist
}
