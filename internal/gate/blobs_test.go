package gate

import (
	"archive/tar"
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/yoho-build/yoho/internal/remote"
	"github.com/yoho-build/yoho/internal/transport"
)

type captureHost struct {
	*fakeHost
	onRun func(cmd remote.Cmd) error
}

func (c *captureHost) Run(ctx context.Context, cmd remote.Cmd) error {
	if c.onRun != nil {
		if err := c.onRun(cmd); err != nil {
			return err
		}
		if cmd.Script == transport.LoadScript {
			return nil
		}
	}
	return c.fakeHost.Run(ctx, cmd)
}

func framePayload(b []byte) *bytes.Buffer {
	var wire bytes.Buffer
	var hdr [4]byte
	binary.BigEndian.PutUint32(hdr[:], uint32(len(b)))
	wire.Write(hdr[:])
	wire.Write(b)
	binary.BigEndian.PutUint32(hdr[:], 0)
	wire.Write(hdr[:])
	return &wire
}

type fakeBlobStore struct {
	available bool
	why       string
	blobs     map[string][]byte
}

func (f *fakeBlobStore) Available(context.Context, remote.Host) (bool, string) {
	return f.available, f.why
}

func (f *fakeBlobStore) ListDigests(context.Context) (map[string]bool, error) {
	out := make(map[string]bool, len(f.blobs))
	for d := range f.blobs {
		out[d] = true
	}
	return out, nil
}

func (f *fakeBlobStore) ReadBlob(_ context.Context, digest string, maxBytes int64) ([]byte, error) {
	b, ok := f.blobs[digest]
	if !ok {
		return nil, fmt.Errorf("blob %s not found", digest)
	}
	if int64(len(b)) > maxBytes {
		return nil, fmt.Errorf("blob %s exceeds limit", digest)
	}
	return b, nil
}

func (f *fakeBlobStore) CopyBlob(_ context.Context, digest string, w io.Writer) (int64, error) {
	b, ok := f.blobs[digest]
	if !ok {
		return 0, fmt.Errorf("blob %s not found", digest)
	}
	n, err := w.Write(b)
	return int64(n), err
}

func digestOf(b []byte) string {
	s := sha256.Sum256(b)
	return "sha256:" + hex.EncodeToString(s[:])
}

func clientWithStore(t *testing.T, member string, h remote.Host, store BlobStore) *remote.Gate {
	t.Helper()
	exec := func(ctx context.Context, argv []string, stdin io.Reader, stdout, _ io.Writer) error {
		for _, a := range argv {
			if a == "-O" {
				return nil
			}
		}
		code := Serve(ctx, Options{
			Member: member, Key: "SHA256:k", Version: "0.9.0",
			In: stdin, Out: stdout, Boot: "boot-1", BlobStore: store,
			HostFor: func(string) (remote.Host, error) { return h, nil },
		})
		if code != 0 {
			return exitCode(code)
		}
		return nil
	}
	s, err := remote.NewSSH("srv", "yoho-gate@example.com", false, remote.SSHOptions{Exec: exec, ControlDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	return remote.NewGate(s, "shop", "production")
}

func makeOCIImageBlobs(app, dest string, layers [][]byte) (manDig string, cfgDig string, layerDigs []string, all map[string][]byte) {
	all = map[string][]byte{}
	cfgBytes, _ := json.Marshal(map[string]any{
		"architecture": "amd64",
		"os":           "linux",
		"config": map[string]any{
			"Labels": map[string]string{"yoho.app": app, "yoho.destination": dest},
		},
	})
	cfgDig = digestOf(cfgBytes)
	all[cfgDig] = cfgBytes
	var ldescs []map[string]any
	for _, lb := range layers {
		d := digestOf(lb)
		all[d] = lb
		layerDigs = append(layerDigs, d)
		ldescs = append(ldescs, map[string]any{
			"mediaType": "application/vnd.oci.image.layer.v1.tar+gzip",
			"digest":    d,
			"size":      len(lb),
		})
	}
	manBytes, _ := json.Marshal(map[string]any{
		"schemaVersion": 2,
		"mediaType":     "application/vnd.oci.image.manifest.v1+json",
		"config":        map[string]any{"mediaType": "application/vnd.oci.image.config.v1+json", "digest": cfgDig, "size": len(cfgBytes)},
		"layers":        ldescs,
	})
	manDig = digestOf(manBytes)
	all[manDig] = manBytes
	return manDig, cfgDig, layerDigs, all
}

func makePartialTarGz(t *testing.T, ref, manDig string, manSize int, includedBlobs map[string][]byte, extraEntries map[string][]byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	write := func(name string, b []byte) {
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o644, Size: int64(len(b)), Typeflag: tar.TypeReg}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write(b); err != nil {
			t.Fatal(err)
		}
	}
	write("oci-layout", []byte(`{"imageLayoutVersion":"1.0.0"}`))
	idx, _ := json.Marshal(map[string]any{
		"schemaVersion": 2,
		"manifests": []map[string]any{{
			"mediaType": "application/vnd.oci.image.manifest.v1+json",
			"digest":    manDig,
			"size":      manSize,
			"annotations": map[string]string{
				"io.containerd.image.name":          ref,
				"org.opencontainers.image.ref.name": ref,
			},
		}},
	})
	write("index.json", idx)
	for d, b := range includedBlobs {
		write("blobs/sha256/"+strings.TrimPrefix(d, "sha256:"), b)
	}
	for name, b := range extraEntries {
		write(name, b)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestGateHelloAndBlobsAppIsolation(t *testing.T) {
	setup(t, "members:\n  alice: {verbs: [deploy, logs, releases, ps]}\n  bob: {verbs: [logs, ps]}\n")
	writeSettings(t, Settings{})
	shopBase := bytes.Repeat([]byte("S"), 4096)
	otherSecretLayer := bytes.Repeat([]byte("X"), 4096)
	shopMan, _, shopLayers, shopBlobs := makeOCIImageBlobs("shop", "production", [][]byte{shopBase})
	otherMan, _, otherLayers, otherBlobs := makeOCIImageBlobs("other", "production", [][]byte{otherSecretLayer})

	store := &fakeBlobStore{available: true, blobs: map[string][]byte{}}
	for d, b := range shopBlobs {
		store.blobs[d] = b
	}
	for d, b := range otherBlobs {
		store.blobs[d] = b
	}
	_ = otherMan

	h := &fakeHost{reply: func(script string) (string, error) {
		if strings.Contains(script, "docker images --no-trunc") {
			return fmt.Sprintf("yoho/shop-production-web:v1|%s\n", shopMan), nil
		}
		return "", nil
	}}

	// hello reports LayerUpload=true.
	var hr HelloResult
	if err := clientWithStore(t, "alice", h, store).Call(context.Background(), VerbHello, nil, nil, nil, &hr); err != nil {
		t.Fatal(err)
	}
	if !hr.LayerUpload || hr.LayerUploadUnavailable != "" {
		t.Fatalf("unexpected hello: %+v", hr)
	}

	// hello reports unavailable reason when store is unavailable.
	var hr2 HelloResult
	unavail := &fakeBlobStore{available: false, why: "store"}
	if err := clientWithStore(t, "alice", h, unavail).Call(context.Background(), VerbHello, nil, nil, nil, &hr2); err != nil {
		t.Fatal(err)
	}
	if hr2.LayerUpload || hr2.LayerUploadUnavailable != "store" {
		t.Fatalf("unexpected unavailable hello: %+v", hr2)
	}

	// blobs verb returns ONLY shop/production's blob, NEVER other/production's blob!
	var br BlobsResult
	if err := clientWithStore(t, "alice", h, store).Call(context.Background(), VerbBlobs, BlobsArgs{
		Digests: []string{shopLayers[0], otherLayers[0]},
	}, nil, nil, &br); err != nil {
		t.Fatal(err)
	}
	if len(br.Present) != 1 || br.Present[0] != shopLayers[0] {
		t.Fatalf("cross-App isolation breached or missing shop layer: got %v want [%s]", br.Present, shopLayers[0])
	}

	// Read-only Member (bob) is denied blobs verb.
	err := clientWithStore(t, "bob", h, store).Call(context.Background(), VerbBlobs, BlobsArgs{Digests: []string{shopLayers[0]}}, nil, nil, &br)
	var ge *remote.GateError
	if !errors.As(err, &ge) || ge.Code != "denied" {
		t.Fatalf("expected denied for read-only member, got %v", err)
	}

	// Malformed digest is rejected.
	err = clientWithStore(t, "alice", h, store).Call(context.Background(), VerbBlobs, BlobsArgs{Digests: []string{"sha256:short"}}, nil, nil, &br)
	if !errors.As(err, &ge) || ge.Code != "invalid" {
		t.Fatalf("expected invalid digest error, got %v", err)
	}
}

func TestGateLoadPartialArchiveAndSecurityMatrix(t *testing.T) {
	setup(t, "")
	writeSettings(t, Settings{})
	baseLayer := bytes.Repeat([]byte("B"), 8192)
	deltaLayer := []byte("delta-v2")
	otherLayer := bytes.Repeat([]byte("O"), 4096)

	// Old v1 image on Server owns baseLayer; unrelated App owns otherLayer.
	oldMan, _, oldLayers, oldBlobs := makeOCIImageBlobs("shop", "production", [][]byte{baseLayer})
	_, _, _, otherBlobs := makeOCIImageBlobs("other", "production", [][]byte{otherLayer})
	// New v2 image shares baseLayer and adds deltaLayer.
	newMan, newCfg, newLayers, newBlobs := makeOCIImageBlobs("shop", "production", [][]byte{baseLayer, deltaLayer})

	store := &fakeBlobStore{available: true, blobs: map[string][]byte{}}
	for d, b := range oldBlobs {
		store.blobs[d] = b
	}
	for d, b := range otherBlobs {
		store.blobs[d] = b
	}

	var loadedTar []byte
	h := &captureHost{
		fakeHost: &fakeHost{reply: func(script string) (string, error) {
			if strings.Contains(script, "docker images --no-trunc") {
				return fmt.Sprintf("yoho/shop-production-web:v1|%s\n", oldMan), nil
			}
			return "", nil
		}},
		onRun: func(cmd remote.Cmd) error {
			if cmd.Script == transport.LoadScript && cmd.Stdin != nil {
				b, err := io.ReadAll(cmd.Stdin)
				if err != nil {
					return err
				}
				loadedTar = b
			}
			return nil
		},
	}

	ref := "yoho/shop-production-web:v2"
	allowed := map[string]bool{NormalizeRef(ref): true}
	settings := &Settings{Limits: Limits{MaxUploadBytes: 1 << 20, UploadTimeoutSeconds: 30}}

	runPartial := func(payload []byte, lim Limits) error {
		var out bytes.Buffer
		s := *settings
		s.Limits = lim
		c := &call{
			o:       Options{Member: "alice", BlobStore: store},
			req:     &remote.GateRequest{App: "shop", Destination: "production", Verb: VerbDeploy},
			host:    h,
			fw:      remote.NewFrameWriter(&out),
			payload: bufio.NewReader(framePayload(payload)),
			audit:   map[string]any{},
		}
		return c.loadPartialArchive(context.Background(), &s, allowed)
	}

	// 1. Happy path: upload manifest + config + deltaLayer (omitting baseLayer).
	partialOK := makePartialTarGz(t, ref, newMan, len(newBlobs[newMan]), map[string][]byte{
		newMan:       newBlobs[newMan],
		newCfg:       newBlobs[newCfg],
		newLayers[1]: newBlobs[newLayers[1]],
	}, nil)
	if err := runPartial(partialOK, settings.Limits); err != nil {
		t.Fatalf("loadPartialArchive happy path failed: %v", err)
	}
	// Verify reconstructed tar sent to docker load contains oci-layout, normalized index.json,
	// manifest, config, deltaLayer, AND reused baseLayer!
	gotFiles := map[string][]byte{}
	tr := tar.NewReader(bytes.NewReader(loadedTar))
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("reconstructed tar invalid: %v", err)
		}
		b, _ := io.ReadAll(tr)
		gotFiles[hdr.Name] = b
	}
	if string(gotFiles["blobs/sha256/"+strings.TrimPrefix(oldLayers[0], "sha256:")]) != string(baseLayer) {
		t.Fatal("reconstructed tar missing reused base layer bytes")
	}
	if string(gotFiles["blobs/sha256/"+strings.TrimPrefix(newLayers[1], "sha256:")]) != string(deltaLayer) {
		t.Fatal("reconstructed tar missing uploaded delta layer bytes")
	}
	if !strings.Contains(string(gotFiles["index.json"]), `"io.containerd.image.name":"docker.io/yoho/shop-production-web:v2"`) {
		t.Fatalf("reconstructed index.json not normalized: %s", gotFiles["index.json"])
	}

	// 2. Cross-App blob mount attack: manifest references other/production's layer without uploading it -> missing-blobs.
	attackMan, attackCfg, _, attackBlobs := makeOCIImageBlobs("shop", "production", [][]byte{otherLayer})
	attackTar := makePartialTarGz(t, ref, attackMan, len(attackBlobs[attackMan]), map[string][]byte{
		attackMan: attackBlobs[attackMan],
		attackCfg: attackBlobs[attackCfg],
	}, nil)
	err := runPartial(attackTar, settings.Limits)
	var ge *remote.GateError
	if !errors.As(err, &ge) || ge.Code != "missing-blobs" {
		t.Fatalf("cross-App blob mount must fail with missing-blobs, got %v", err)
	}

	// 3. Digest mismatch on uploaded blob -> invalid.
	corruptTar := makePartialTarGz(t, ref, newMan, len(newBlobs[newMan]), map[string][]byte{
		newMan:       newBlobs[newMan],
		newCfg:       newBlobs[newCfg],
		newLayers[1]: []byte("tampered"),
	}, nil)
	if err := runPartial(corruptTar, settings.Limits); !errors.As(err, &ge) || ge.Code != "invalid" {
		t.Fatalf("digest mismatch must fail invalid, got %v", err)
	}

	// 4. Smuggled manifest.json -> invalid.
	smuggleTar := makePartialTarGz(t, ref, newMan, len(newBlobs[newMan]), map[string][]byte{
		newMan:       newBlobs[newMan],
		newCfg:       newBlobs[newCfg],
		newLayers[1]: newBlobs[newLayers[1]],
	}, map[string][]byte{"manifest.json": []byte(`[]`)})
	if err := runPartial(smuggleTar, settings.Limits); !errors.As(err, &ge) || ge.Code != "invalid" {
		t.Fatalf("smuggled manifest.json must fail invalid, got %v", err)
	}

	// 5. Foreign tag -> denied.
	foreignTagTar := makePartialTarGz(t, "other/evil:latest", newMan, len(newBlobs[newMan]), map[string][]byte{
		newMan:       newBlobs[newMan],
		newCfg:       newBlobs[newCfg],
		newLayers[1]: newBlobs[newLayers[1]],
	}, nil)
	if err := runPartial(foreignTagTar, settings.Limits); !errors.As(err, &ge) || ge.Code != "denied" {
		t.Fatalf("foreign tag must fail denied, got %v", err)
	}

	// 6. Foreign yoho.app label inside uploaded config -> denied.
	spoofMan, spoofCfg, spoofLayers, spoofBlobs := makeOCIImageBlobs("other", "production", [][]byte{deltaLayer})
	spoofTar := makePartialTarGz(t, ref, spoofMan, len(spoofBlobs[spoofMan]), map[string][]byte{
		spoofMan:       spoofBlobs[spoofMan],
		spoofCfg:       spoofBlobs[spoofCfg],
		spoofLayers[0]: spoofBlobs[spoofLayers[0]],
	}, nil)
	if err := runPartial(spoofTar, settings.Limits); !errors.As(err, &ge) || ge.Code != "denied" {
		t.Fatalf("foreign config label must fail denied, got %v", err)
	}

	// 7. Stray unreferenced blob -> invalid.
	strayDig := digestOf([]byte("stray"))
	strayTar := makePartialTarGz(t, ref, newMan, len(newBlobs[newMan]), map[string][]byte{
		newMan:       newBlobs[newMan],
		newCfg:       newBlobs[newCfg],
		newLayers[1]: newBlobs[newLayers[1]],
		strayDig:     []byte("stray"),
	}, nil)
	if err := runPartial(strayTar, settings.Limits); !errors.As(err, &ge) || ge.Code != "invalid" {
		t.Fatalf("stray blob must fail invalid, got %v", err)
	}

	// 8. Reconstructed total exceeds MaxUploadBytes -> denied (tooLarge).
	if err := runPartial(partialOK, Limits{MaxUploadBytes: 4096, UploadTimeoutSeconds: 30}); !errors.As(err, &ge) || ge.Code != "denied" {
		t.Fatalf("oversize reconstructed image must fail denied, got %v", err)
	}

	// 9. Archive && PartialArchive mutually exclusive.
	err = clientWithStore(t, "alice", h, store).Call(context.Background(), VerbDeploy, DeployArgs{
		Version: "v2", Compose: "services:\n  web:\n    image: " + ref + "\n", Built: []string{"web"},
		Archive: true, PartialArchive: true,
	}, nil, nil, nil)
	if !errors.As(err, &ge) || ge.Code != "invalid" {
		t.Fatalf("Archive && PartialArchive must fail invalid, got %v", err)
	}
}

// tarBlock is one raw ustar header block (for entries archive/tar won't write).
func tarBlock(name string, typeflag byte, size int64) []byte {
	b := make([]byte, 512)
	copy(b[0:100], name)
	copy(b[100:108], "0000644\x00")
	copy(b[108:116], "0000000\x00")
	copy(b[116:124], "0000000\x00")
	copy(b[124:136], fmt.Sprintf("%011o\x00", size))
	copy(b[136:148], "00000000000\x00")
	b[156] = typeflag
	copy(b[257:265], "ustar\x0000")
	for i := 148; i < 156; i++ {
		b[i] = ' '
	}
	var sum int64
	for _, c := range b {
		sum += int64(c)
	}
	copy(b[148:156], fmt.Sprintf("%06o\x00 ", sum))
	return b
}

func pad512(b []byte) []byte {
	if r := len(b) % 512; r != 0 {
		b = append(b, make([]byte, 512-r)...)
	}
	return b
}

func paxRecord(k, v string) string {
	rec := " " + k + "=" + v + "\n"
	n := len(rec)
	for {
		s := fmt.Sprintf("%d%s", n, rec)
		if len(s) == n {
			return s
		}
		n = len(s)
	}
}

func partialHarness(t *testing.T, store *fakeBlobStore, ownedImage string, allowedRef string) (func([]byte, Limits) error, *[]byte) {
	t.Helper()
	loaded := new([]byte)
	h := &captureHost{
		fakeHost: &fakeHost{reply: func(script string) (string, error) {
			if strings.Contains(script, "docker images --no-trunc") && ownedImage != "" {
				return "yoho/shop-production-web:v1|" + ownedImage + "\n", nil
			}
			return "", nil
		}},
		onRun: func(cmd remote.Cmd) error {
			if cmd.Script == transport.LoadScript && cmd.Stdin != nil {
				b, err := io.ReadAll(cmd.Stdin)
				*loaded = b
				return err
			}
			return nil
		},
	}
	allowed := map[string]bool{NormalizeRef(allowedRef): true}
	return func(payload []byte, lim Limits) error {
		var out bytes.Buffer
		c := &call{
			o:       Options{Member: "alice", BlobStore: store},
			req:     &remote.GateRequest{App: "shop", Destination: "production", Verb: VerbDeploy},
			host:    h,
			fw:      remote.NewFrameWriter(&out),
			payload: bufio.NewReader(framePayload(payload)),
			audit:   map[string]any{},
		}
		return c.loadPartialArchive(context.Background(), &Settings{Limits: lim}, allowed)
	}, loaded
}

func rawPartialTar(t *testing.T, index []byte, blobs map[string][]byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	write := func(name string, b []byte) {
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o644, Size: int64(len(b)), Typeflag: tar.TypeReg}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write(b); err != nil {
			t.Fatal(err)
		}
	}
	write("oci-layout", []byte(`{"imageLayoutVersion":"1.0.0"}`))
	write("index.json", index)
	for d, b := range blobs {
		write("blobs/sha256/"+strings.TrimPrefix(d, "sha256:"), b)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// A duplicate, differently cased "manifests" key must not let Docker load a
// tag the Gate never checked.
func TestGatePartialArchiveValidatesLoadedIndex(t *testing.T) {
	setup(t, "")
	writeSettings(t, Settings{})
	layer := []byte("layer")
	man, cfg, layers, blobs := makeOCIImageBlobs("shop", "production", [][]byte{layer})
	ref := "yoho/shop-production-web:v2"
	desc := func(name string) map[string]any {
		return map[string]any{
			"mediaType": "application/vnd.oci.image.manifest.v1+json", "digest": man, "size": len(blobs[man]),
			"annotations": map[string]string{"io.containerd.image.name": name, "org.opencontainers.image.ref.name": name},
		}
	}
	evil, _ := json.Marshal([]any{desc("other/evil:latest")})
	good, _ := json.Marshal([]any{desc(ref)})
	index := []byte(`{"schemaVersion":2,"manifests":` + string(evil) + `,"Manifests":` + string(good) + `}`)
	run, _ := partialHarness(t, &fakeBlobStore{available: true, blobs: map[string][]byte{}}, "", ref)
	err := run(rawPartialTar(t, index, map[string][]byte{man: blobs[man], cfg: blobs[cfg], layers[0]: layer}), Limits{MaxUploadBytes: 1 << 20, UploadTimeoutSeconds: 30})
	var ge *remote.GateError
	if !errors.As(err, &ge) || ge.Code != "denied" {
		t.Fatalf("ambiguous index must be denied, got %v", err)
	}
}

func sparseArchive(t *testing.T, prefix []byte, realSize int64) []byte {
	t.Helper()
	name := "blobs/sha256/" + strings.Repeat("a", 64)
	pax := paxRecord("GNU.sparse.major", "1") + paxRecord("GNU.sparse.minor", "0") +
		paxRecord("GNU.sparse.name", name) + paxRecord("GNU.sparse.realsize", fmt.Sprint(realSize))
	sparseMap := pad512([]byte(fmt.Sprintf("1\n%d\n1\n", realSize-1)))
	data := append(sparseMap, 'x')

	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	entries := []struct {
		n string
		b []byte
	}{{"oci-layout", []byte(`{"imageLayoutVersion":"1.0.0"}`)}, {"index.json", []byte(`{"schemaVersion":2,"manifests":[]}`)}}
	if prefix != nil {
		entries = append(entries, struct {
			n string
			b []byte
		}{"blobs/sha256/" + strings.TrimPrefix(digestOf(prefix), "sha256:"), prefix})
	}
	for _, e := range entries {
		if err := tw.WriteHeader(&tar.Header{Name: e.n, Mode: 0o644, Size: int64(len(e.b)), Typeflag: tar.TypeReg}); err != nil {
			t.Fatal(err)
		}
		tw.Write(e.b)
	}
	tw.Flush()
	raw := append([]byte{}, buf.Bytes()...)
	raw = append(raw, tarBlock("PaxHeaders/x", 'x', int64(len(pax)))...)
	raw = append(raw, pad512([]byte(pax))...)
	raw = append(raw, tarBlock("GNUSparseFile.0/x", '0', int64(len(data)))...)
	raw = append(raw, pad512(data)...)
	return append(raw, make([]byte, 1024)...)
}

// A PAX sparse entry expands to logical bytes that never pass the stream
// limit; the Gate must refuse it before writing them, also when the declared
// size would overflow the running total.
func TestGatePartialArchiveRefusesSparseOversize(t *testing.T) {
	setup(t, "")
	writeSettings(t, Settings{})
	ref := "yoho/shop-production-web:v2"
	for name, raw := range map[string][]byte{
		"over limit": sparseArchive(t, nil, 8<<20),
		"overflow":   sparseArchive(t, []byte("small"), math.MaxInt64),
	} {
		t.Run(name, func(t *testing.T) {
			run, _ := partialHarness(t, &fakeBlobStore{available: true, blobs: map[string][]byte{}}, "", ref)
			done := make(chan error, 1)
			go func() { done <- run(raw, Limits{MaxUploadBytes: 1 << 20, UploadTimeoutSeconds: 30}) }()
			select {
			case err := <-done:
				var ge *remote.GateError
				if !errors.As(err, &ge) || ge.Code != "denied" {
					t.Fatalf("sparse entry beyond the limit must be refused as too large, got %v", err)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("sparse entry was written to disk")
			}
		})
	}
}

// Repeated references across nested indexes must not multiply work.
func TestGatePartialArchiveWalksRepeatedDescriptorsOnce(t *testing.T) {
	setup(t, "")
	writeSettings(t, Settings{})
	layer := []byte("layer")
	man, cfg, layers, blobs := makeOCIImageBlobs("shop", "production", [][]byte{layer})
	upload := map[string][]byte{man: blobs[man], cfg: blobs[cfg], layers[0]: layer}
	child := map[string]any{"mediaType": "application/vnd.oci.image.manifest.v1+json", "digest": man, "size": len(blobs[man])}
	const fan = 200
	for range 3 {
		ms := make([]any, fan)
		for i := range ms {
			ms[i] = child
		}
		b, _ := json.Marshal(map[string]any{"schemaVersion": 2, "mediaType": "application/vnd.oci.image.index.v1+json", "manifests": ms})
		d := digestOf(b)
		upload[d] = b
		child = map[string]any{"mediaType": "application/vnd.oci.image.index.v1+json", "digest": d, "size": len(b)}
	}
	ref := "yoho/shop-production-web:v2"
	child["annotations"] = map[string]string{"io.containerd.image.name": ref, "org.opencontainers.image.ref.name": ref}
	index, _ := json.Marshal(map[string]any{"schemaVersion": 2, "manifests": []any{child}})
	run, _ := partialHarness(t, &fakeBlobStore{available: true, blobs: map[string][]byte{}}, "", ref)
	done := make(chan error, 1)
	go func() {
		done <- run(rawPartialTar(t, index, upload), Limits{MaxUploadBytes: 1 << 20, UploadTimeoutSeconds: 30})
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("descriptor walk did not finish: repeated references are re-walked")
	}
}

// An owned index can hold a variant whose config belongs to another App
// Destination; its layers must not be offered.
func TestGateBlobsChecksEveryManifestOwner(t *testing.T) {
	setup(t, "members:\n  alice: {verbs: [deploy]}\n")
	writeSettings(t, Settings{})
	shopMan, _, shopLayers, shopBlobs := makeOCIImageBlobs("shop", "production", [][]byte{[]byte("shop")})
	otherMan, _, otherLayers, otherBlobs := makeOCIImageBlobs("other", "production", [][]byte{[]byte("other")})
	store := &fakeBlobStore{available: true, blobs: map[string][]byte{}}
	for d, b := range shopBlobs {
		store.blobs[d] = b
	}
	for d, b := range otherBlobs {
		store.blobs[d] = b
	}
	idx, _ := json.Marshal(map[string]any{"schemaVersion": 2, "manifests": []any{
		map[string]any{"digest": shopMan, "size": len(shopBlobs[shopMan]), "platform": map[string]string{"os": "linux"}},
		map[string]any{"digest": otherMan, "size": len(otherBlobs[otherMan]), "platform": map[string]string{"os": "linux"}},
	}})
	idxDig := digestOf(idx)
	store.blobs[idxDig] = idx
	h := &fakeHost{reply: func(script string) (string, error) {
		if strings.Contains(script, "docker images --no-trunc") {
			return "yoho/shop-production-web:v1|" + idxDig + "\n", nil
		}
		return "", nil
	}}
	var br BlobsResult
	if err := clientWithStore(t, "alice", h, store).Call(context.Background(), VerbBlobs, BlobsArgs{
		Digests: []string{shopLayers[0], otherLayers[0]},
	}, nil, nil, &br); err != nil {
		t.Fatal(err)
	}
	if len(br.Present) != 1 || br.Present[0] != shopLayers[0] {
		t.Fatalf("got %v, want only %s", br.Present, shopLayers[0])
	}
}

// A blob shaped as both manifest and index must be refused: Docker would
// follow its "manifests" while the Gate checked only its layers.
func TestGatePartialArchiveRefusesPolyglotManifest(t *testing.T) {
	setup(t, "")
	writeSettings(t, Settings{})
	layer := []byte("layer")
	man, cfg, layers, blobs := makeOCIImageBlobs("shop", "production", [][]byte{layer})
	evilMan, _, _, evilBlobs := makeOCIImageBlobs("shop", "production", [][]byte{[]byte("not uploaded")})
	poly, _ := json.Marshal(map[string]any{
		"schemaVersion": 2,
		"config":        map[string]any{"digest": cfg, "size": len(blobs[cfg])},
		"layers":        []any{map[string]any{"digest": layers[0], "size": len(layer)}, map[string]any{"digest": evilMan, "size": len(evilBlobs[evilMan])}},
		"manifests":     []any{map[string]any{"mediaType": "application/vnd.oci.image.manifest.v1+json", "digest": evilMan, "size": len(evilBlobs[evilMan])}},
	})
	polyDig := digestOf(poly)
	ref := "yoho/shop-production-web:v2"
	index, _ := json.Marshal(map[string]any{"schemaVersion": 2, "manifests": []any{map[string]any{
		"mediaType": "application/vnd.oci.image.index.v1+json", "digest": polyDig, "size": len(poly),
		"annotations": map[string]string{"io.containerd.image.name": ref},
	}}})
	_ = man
	run, _ := partialHarness(t, &fakeBlobStore{available: true, blobs: map[string][]byte{}}, "", ref)
	err := run(rawPartialTar(t, index, map[string][]byte{polyDig: poly, cfg: blobs[cfg], layers[0]: layer, evilMan: evilBlobs[evilMan]}), Limits{MaxUploadBytes: 1 << 20, UploadTimeoutSeconds: 30})
	var ge *remote.GateError
	if !errors.As(err, &ge) || ge.Code != "invalid" {
		t.Fatalf("polyglot manifest/index must be invalid, got %v", err)
	}
}

// `docker save --platform` keeps a nested index that lists other platforms
// and attestations without their blobs; the partial archive the CLI writes
// from such an export must still load through the Gate.
func TestGatePartialArchiveFromPlatformFilteredExport(t *testing.T) {
	setup(t, "")
	writeSettings(t, Settings{})
	base := bytes.Repeat([]byte("B"), 4096)
	delta := []byte("delta")
	oldMan, _, _, oldBlobs := makeOCIImageBlobs("shop", "production", [][]byte{base})
	man, cfg, layers, blobs := makeOCIImageBlobs("shop", "production", [][]byte{base, delta})
	const mt = "application/vnd.oci.image.manifest.v1+json"
	nested, _ := json.Marshal(map[string]any{
		"schemaVersion": 2, "mediaType": "application/vnd.oci.image.index.v1+json",
		"manifests": []any{
			map[string]any{"mediaType": mt, "digest": man, "size": len(blobs[man]), "platform": map[string]string{"os": "linux", "architecture": "amd64"}},
			map[string]any{"mediaType": mt, "digest": digestOf([]byte("arm64 manifest")), "size": 14, "platform": map[string]string{"os": "linux", "architecture": "arm64"}},
			map[string]any{"mediaType": mt, "digest": digestOf([]byte("attestation")), "size": 11, "platform": map[string]string{"os": "unknown", "architecture": "unknown"}},
		},
	})
	nestedDig := digestOf(nested)
	ref := "yoho/shop-production-web:v2"
	index, _ := json.Marshal(map[string]any{"schemaVersion": 2, "manifests": []any{map[string]any{
		"mediaType": "application/vnd.oci.image.index.v1+json", "digest": nestedDig, "size": len(nested),
		"annotations": map[string]string{"io.containerd.image.name": "docker.io/" + ref, "org.opencontainers.image.ref.name": "v2"},
	}}})
	export := rawPartialTar(t, index, map[string][]byte{nestedDig: nested, man: blobs[man], cfg: blobs[cfg], layers[0]: base, layers[1]: delta})
	arc, err := transport.IndexOCIArchive(bytes.NewReader(export), "linux/amd64", []string{ref})
	if err != nil {
		t.Fatal(err)
	}
	var partial bytes.Buffer
	if err := transport.WritePartialOCIArchive(&partial, bytes.NewReader(export), arc, []string{layers[0]}, true); err != nil {
		t.Fatal(err)
	}
	store := &fakeBlobStore{available: true, blobs: oldBlobs}
	run, loaded := partialHarness(t, store, oldMan, ref)
	if err := run(partial.Bytes(), Limits{MaxUploadBytes: 1 << 20, UploadTimeoutSeconds: 30}); err != nil {
		t.Fatalf("partial archive from a platform-filtered export must load: %v", err)
	}
	if !bytes.Contains(*loaded, base) || !bytes.Contains(*loaded, delta) {
		t.Fatal("reconstructed archive is missing the reused or uploaded layer")
	}
}
