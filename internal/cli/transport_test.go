package cli

import (
	"archive/tar"
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/yoho-build/yoho/internal/config"
	"github.com/yoho-build/yoho/internal/gate"
	"github.com/yoho-build/yoho/internal/remote"
	"github.com/yoho-build/yoho/internal/transport"
	"github.com/yoho-build/yoho/internal/ui"
)

func TestTransportDecisionOutput(t *testing.T) {
	for _, mode := range []ui.Mode{ui.Human, ui.JSON} {
		var out bytes.Buffer
		a := &app{ui: ui.New(&out, mode, false)}
		d := transport.Fallback("store")
		a.transportDecision("server", d)
		if mode == ui.JSON {
			var event map[string]any
			if err := json.Unmarshal(out.Bytes(), &event); err != nil {
				t.Fatal(err)
			}
			for k, v := range map[string]string{"event": "transport", "mode": "load", "host": "server", "reason": d.Reason, "hint": d.Hint} {
				if event[k] != v {
					t.Fatalf("%s: %v want %s", k, event[k], v)
				}
			}
		} else if strings.Count(out.String(), "\n") != 1 || !strings.Contains(out.String(), d.Reason) || !strings.Contains(out.String(), d.Hint) {
			t.Fatal(out.String())
		}
	}
}

func TestTransportDecisionWithoutHint(t *testing.T) {
	var out bytes.Buffer
	a := &app{ui: ui.New(&out, ui.Human, false)}
	a.transportDecision("server", transport.Decision{Mode: "load", Reason: "explicit transport"})
	if strings.Contains(out.String(), "hint:") || !strings.Contains(out.String(), "server: load: explicit transport") {
		t.Fatal(out.String())
	}
}

func TestScopedShipRefusesPusshBeforeCommands(t *testing.T) {
	var out bytes.Buffer
	a := &app{cfg: &config.Config{Transport: config.Transport{Mode: "pussh"}}, ui: ui.New(&out, ui.JSON, false)}
	_, err := a.scopedShip(context.Background(), nil, nil, []string{"x:1"}, "linux/amd64")
	if err == nil || !strings.Contains(err.Error(), "not available through the Gate") {
		t.Fatalf("%v", err)
	}
	if out.Len() != 0 {
		t.Fatal(out.String())
	}
}

func TestScopedTransportDecisions(t *testing.T) {
	for _, tc := range []struct {
		name     string
		mode     string
		hello    *gate.HelloResult
		wantMode string
		wantSub  string
	}{
		{"layer upload available", "auto", &gate.HelloResult{LayerUpload: true}, transport.MethodLayers, "Gate layer-aware upload available"},
		{"server lacks containerd store", "auto", &gate.HelloResult{LayerUploadUnavailable: "store"}, transport.MethodLoad, "lacks containerd image store"},
		{"server lacks ctr", "auto", &gate.HelloResult{LayerUploadUnavailable: "ctr"}, transport.MethodLoad, "containerd CLI"},
		{"older gate", "auto", &gate.HelloResult{}, transport.MethodLoad, "predates layer uploads"},
		{"explicit load", "load", &gate.HelloResult{LayerUpload: true}, transport.MethodLoad, "explicit transport"},
		{"explicit registry", "registry", &gate.HelloResult{LayerUpload: true}, transport.MethodRegistry, "explicit transport"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := &app{cfg: &config.Config{Transport: config.Transport{Mode: tc.mode}}}
			d, err := a.scopedTransport(tc.hello)
			if err != nil {
				t.Fatal(err)
			}
			if d.Mode != tc.wantMode || !strings.Contains(d.Reason, tc.wantSub) {
				t.Fatalf("got %+v want mode=%s sub=%q", d, tc.wantMode, tc.wantSub)
			}
		})
	}
}

func TestScopedShipLayerReuseAndFallbacks(t *testing.T) {
	ref := "yoho/shop-production-web:v2"
	baseLayer := bytes.Repeat([]byte("base-layer-bytes"), 1024)
	deltaLayer := []byte("small-delta-v2")
	sumHex := func(b []byte) string {
		s := sha256.Sum256(b)
		return hex.EncodeToString(s[:])
	}
	baseHex, deltaHex := sumHex(baseLayer), sumHex(deltaLayer)
	baseDig, deltaDig := "sha256:"+baseHex, "sha256:"+deltaHex

	cfgBytes := []byte(`{"architecture":"amd64","os":"linux"}`)
	cfgHex := sumHex(cfgBytes)
	manBytes, _ := json.Marshal(map[string]any{
		"schemaVersion": 2,
		"mediaType":     "application/vnd.oci.image.manifest.v1+json",
		"config":        map[string]any{"mediaType": "application/vnd.oci.image.config.v1+json", "digest": "sha256:" + cfgHex, "size": len(cfgBytes)},
		"layers": []map[string]any{
			{"mediaType": "application/vnd.oci.image.layer.v1.tar+gzip", "digest": baseDig, "size": len(baseLayer)},
			{"mediaType": "application/vnd.oci.image.layer.v1.tar+gzip", "digest": deltaDig, "size": len(deltaLayer)},
		},
	})
	manHex := sumHex(manBytes)
	idxBytes, _ := json.Marshal(map[string]any{
		"schemaVersion": 2,
		"manifests": []map[string]any{{
			"mediaType":   "application/vnd.oci.image.manifest.v1+json",
			"digest":      "sha256:" + manHex,
			"size":        len(manBytes),
			"annotations": map[string]string{"io.containerd.image.name": "docker.io/" + ref},
		}},
	})
	writeOCITar := func(w io.Writer) error {
		tw := tar.NewWriter(w)
		files := []struct {
			name string
			data []byte
		}{
			{"oci-layout", []byte(`{"imageLayoutVersion":"1.0.0"}`)},
			{"index.json", idxBytes},
			{"blobs/sha256/" + manHex, manBytes},
			{"blobs/sha256/" + cfgHex, cfgBytes},
			{"blobs/sha256/" + baseHex, baseLayer},
			{"blobs/sha256/" + deltaHex, deltaLayer},
		}
		for _, f := range files {
			if err := tw.WriteHeader(&tar.Header{Name: f.name, Mode: 0o644, Size: int64(len(f.data)), Typeflag: tar.TypeReg}); err != nil {
				return err
			}
			if _, err := tw.Write(f.data); err != nil {
				return err
			}
		}
		return tw.Close()
	}

	oldFP, oldSaveFile, oldSave := scopedLocalFingerprints, scopedSaveArchiveToFile, scopedSaveArchive
	t.Cleanup(func() {
		scopedLocalFingerprints, scopedSaveArchiveToFile, scopedSaveArchive = oldFP, oldSaveFile, oldSave
	})
	scopedLocalFingerprints = func(context.Context, []string, string) (map[string]string, error) {
		return map[string]string{ref: "sha256:" + manHex}, nil
	}
	scopedSaveArchiveToFile = func(_ context.Context, _ []string, _ string, dst string) error {
		f, err := os.Create(dst)
		if err != nil {
			return err
		}
		defer f.Close()
		return writeOCITar(f)
	}
	scopedSaveArchive = func(_ context.Context, _ []string, _ string, w io.Writer) error {
		gz := gzip.NewWriter(w)
		if err := writeOCITar(gz); err != nil {
			return err
		}
		return gz.Close()
	}

	readTarEntries := func(t *testing.T, r io.ReadCloser) (map[string]bool, int) {
		t.Helper()
		defer r.Close()
		raw, err := io.ReadAll(r)
		if err != nil {
			t.Fatal(err)
		}
		gr, err := gzip.NewReader(bytes.NewReader(raw))
		if err != nil {
			t.Fatal(err)
		}
		defer gr.Close()
		tr := tar.NewReader(gr)
		names := map[string]bool{}
		for {
			h, err := tr.Next()
			if err == io.EOF {
				break
			}
			if err != nil {
				t.Fatal(err)
			}
			names[h.Name] = true
		}
		return names, len(raw)
	}

	newFakeGate := func(t *testing.T, present []string, verbs *[]string) *remote.Gate {
		t.Helper()
		exec := func(_ context.Context, argv []string, stdin io.Reader, stdout, _ io.Writer) error {
			for _, a := range argv {
				if a == "-O" {
					return nil
				}
			}
			line, err := bufio.NewReader(stdin).ReadBytes('\n')
			if err != nil {
				return err
			}
			var req remote.GateRequest
			if err := json.Unmarshal(line, &req); err != nil {
				return err
			}
			*verbs = append(*verbs, req.Verb)
			var res any
			switch req.Verb {
			case "images":
				res = []string{ref}
			case gate.VerbBlobs:
				res = gate.BlobsResult{Present: present}
			default:
				t.Fatalf("unexpected verb %s", req.Verb)
			}
			raw, _ := json.Marshal(res)
			b, _ := json.Marshal(remote.GateFrame{Result: raw})
			_, err = stdout.Write(append(b, '\n'))
			return err
		}
		s, err := remote.NewSSH("srv", "yoho-gate@example.com", false, remote.SSHOptions{Exec: exec, ControlDir: t.TempDir()})
		if err != nil {
			t.Fatal(err)
		}
		return remote.NewGate(s, "shop", "production")
	}

	// 1. Warm layer-aware upload omits cached base layer and provides FullFallback.
	var verbs []string
	var out bytes.Buffer
	a := &app{cfg: &config.Config{Transport: config.Transport{Mode: "auto"}}, ui: ui.New(&out, ui.Human, false)}
	ship, err := a.scopedShip(context.Background(), newFakeGate(t, []string{baseDig}, &verbs), &gate.HelloResult{LayerUpload: true}, []string{ref}, "linux/amd64")
	if err != nil {
		t.Fatal(err)
	}
	defer ship.Cleanup()
	if !ship.Partial || ship.FullFallback == nil {
		t.Fatalf("expected partial upload with FullFallback, got %+v", ship)
	}
	partialEntries, partialSize := readTarEntries(t, ship.Payload)
	if partialEntries["blobs/sha256/"+baseHex] || !partialEntries["blobs/sha256/"+deltaHex] {
		t.Fatalf("partial archive wrong entries: %v", partialEntries)
	}
	fullReader, err := ship.FullFallback()
	if err != nil {
		t.Fatal(err)
	}
	fullEntries, fullSize := readTarEntries(t, fullReader)
	if !fullEntries["blobs/sha256/"+baseHex] || !fullEntries["blobs/sha256/"+deltaHex] {
		t.Fatalf("full fallback missing layers: %v", fullEntries)
	}
	if partialSize >= fullSize {
		t.Fatalf("partial gzip (%d) should be smaller than full gzip (%d)", partialSize, fullSize)
	}

	// 2. Cold upload (0 cached layers) sends full archive with Partial=false.
	verbs = nil
	ship, err = a.scopedShip(context.Background(), newFakeGate(t, nil, &verbs), &gate.HelloResult{LayerUpload: true}, []string{ref}, "linux/amd64")
	if err != nil {
		t.Fatal(err)
	}
	defer ship.Cleanup()
	if ship.Partial {
		t.Fatal("cold upload should set Partial=false")
	}
	coldEntries, _ := readTarEntries(t, ship.Payload)
	if !coldEntries["blobs/sha256/"+baseHex] || !coldEntries["blobs/sha256/"+deltaHex] {
		t.Fatalf("cold archive missing layers: %v", coldEntries)
	}

	// 3. Older Gate (LayerUpload=false) does not call blobs verb.
	verbs = nil
	ship, err = a.scopedShip(context.Background(), newFakeGate(t, []string{baseDig}, &verbs), &gate.HelloResult{LayerUpload: false}, []string{ref}, "linux/amd64")
	if err != nil {
		t.Fatal(err)
	}
	if ship.Partial {
		t.Fatal("older gate should not use partial upload")
	}
	_, _ = readTarEntries(t, ship.Payload)
	for _, v := range verbs {
		if v == gate.VerbBlobs {
			t.Fatal("older gate must not call blobs verb")
		}
	}

	// 4. Explicit transport.mode=load skips blobs verb even when Gate supports layers.
	verbs = nil
	aLoad := &app{cfg: &config.Config{Transport: config.Transport{Mode: "load"}}, ui: ui.New(&out, ui.Human, false)}
	ship, err = aLoad.scopedShip(context.Background(), newFakeGate(t, []string{baseDig}, &verbs), &gate.HelloResult{LayerUpload: true}, []string{ref}, "linux/amd64")
	if err != nil {
		t.Fatal(err)
	}
	if ship.Partial {
		t.Fatal("explicit load should not use partial upload")
	}
	_, _ = readTarEntries(t, ship.Payload)
	for _, v := range verbs {
		if v == gate.VerbBlobs {
			t.Fatal("explicit load must not call blobs verb")
		}
	}
}

func TestDirectBuilderFatalErrorDoesNotReportTransport(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "ssh"), []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	var out bytes.Buffer
	a := &app{cfg: &config.Config{Builder: config.Builder{Location: "remote", Remote: "build@example.invalid", Direct: config.DirectOn}, Transport: config.Transport{Mode: "pussh"}}, ui: ui.New(&out, ui.JSON, false)}
	h, err := a.directBuilder(context.Background(), nil, []string{"linux/amd64"}, nil)
	if h != nil || err == nil || !strings.Contains(err.Error(), "transport.mode pussh") {
		t.Fatalf("%v %v", h, err)
	}
	if out.Len() != 0 {
		t.Fatal(out.String())
	}
}
