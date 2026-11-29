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
	"strings"
	"testing"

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
