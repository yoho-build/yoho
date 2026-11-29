package transport

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
)

// ErrNotOCILayout is returned when a Docker image archive does not contain an
// OCI image layout (e.g. legacy Docker <= 24 tar without oci-layout/index.json).
var ErrNotOCILayout = errors.New("archive is not an OCI image layout")

const maxOCIMetaBytes = 4 << 20

// OCIBlobLoc records the byte offset and size of one blob inside a tar file.
type OCIBlobLoc struct {
	Digest string
	Offset int64
	Size   int64
}

// OCIImage describes one resolved image inside an OCI layout archive.
type OCIImage struct {
	Ref               string
	ManifestDigest    string
	ManifestMediaType string
	ManifestBytes     []byte
	ConfigDigest      string
	Layers            []ociDescriptor
}

// OCIArchive is an indexed view of an OCI Image Layout tar on disk.
// Layer bytes are never buffered in memory; only small metadata JSON is read.
type OCIArchive struct {
	LayoutBytes  []byte
	IndexBytes   []byte
	Blobs        map[string]OCIBlobLoc // "sha256:<hex>" -> offset/size in tar
	BlobOrder    []string              // deduplicated digests in archive order
	Images       map[string]OCIImage   // normalized ref -> image
	ImageOrder   []string              // requested refs (or discovered normalized refs) in order
	LayerDigests []string              // deduplicated layer digests in archive order
}

func isHex64(s string) bool {
	if len(s) != 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}

// ValidSHA256Digest reports whether d has the form "sha256:<64 lowercase hex>".
func ValidSHA256Digest(d string) bool {
	hex, ok := strings.CutPrefix(d, "sha256:")
	return ok && isHex64(hex)
}

// IndexOCIArchive scans an OCI Image Layout tar without loading layer blobs
// into memory, resolving each image for platform and indexing all blob offsets.
func IndexOCIArchive(r io.ReadSeeker, platform string, refs []string) (*OCIArchive, error) {
	if _, err := r.Seek(0, io.SeekStart); err != nil {
		return nil, fmt.Errorf("seek image archive: %w", err)
	}
	arc := &OCIArchive{
		Blobs:  map[string]OCIBlobLoc{},
		Images: map[string]OCIImage{},
	}
	tr := tar.NewReader(r)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("read image archive: %w", err)
		}
		if hdr.Typeflag != tar.TypeReg && hdr.Typeflag != tar.TypeRegA {
			continue
		}
		name := strings.TrimPrefix(hdr.Name, "./")
		switch {
		case name == "oci-layout":
			if hdr.Size > maxOCIMetaBytes {
				return nil, errors.New("image archive oci-layout is too large")
			}
			b, err := io.ReadAll(tr)
			if err != nil {
				return nil, fmt.Errorf("read oci-layout: %w", err)
			}
			arc.LayoutBytes = b
		case name == "index.json":
			if hdr.Size > maxOCIMetaBytes {
				return nil, errors.New("image archive index.json is too large")
			}
			b, err := io.ReadAll(tr)
			if err != nil {
				return nil, fmt.Errorf("read index.json: %w", err)
			}
			arc.IndexBytes = b
		case strings.HasPrefix(name, "blobs/sha256/"):
			hex := strings.TrimPrefix(name, "blobs/sha256/")
			if !isHex64(hex) {
				continue
			}
			pos, err := r.Seek(0, io.SeekCurrent)
			if err != nil {
				return nil, fmt.Errorf("tell blob offset: %w", err)
			}
			digest := "sha256:" + hex
			if _, dup := arc.Blobs[digest]; !dup {
				arc.BlobOrder = append(arc.BlobOrder, digest)
			}
			arc.Blobs[digest] = OCIBlobLoc{Digest: digest, Offset: pos, Size: hdr.Size}
		}
	}
	if len(arc.LayoutBytes) == 0 || len(arc.IndexBytes) == 0 {
		return nil, ErrNotOCILayout
	}

	readMetaBlob := func(d string) ([]byte, error) {
		loc, ok := arc.Blobs[d]
		if !ok {
			return nil, fmt.Errorf("image archive lacks blob %s", d)
		}
		if loc.Size > maxOCIMetaBytes {
			return nil, fmt.Errorf("image archive metadata blob %s is too large (%d bytes)", d, loc.Size)
		}
		if _, err := r.Seek(loc.Offset, io.SeekStart); err != nil {
			return nil, fmt.Errorf("seek blob %s: %w", d, err)
		}
		b := make([]byte, loc.Size)
		if _, err := io.ReadFull(r, b); err != nil {
			return nil, fmt.Errorf("read blob %s: %w", d, err)
		}
		return b, nil
	}

	var idx ociIndex
	if err := json.Unmarshal(arc.IndexBytes, &idx); err != nil {
		return nil, fmt.Errorf("parse index.json: %w", err)
	}

	seenLayers := map[string]bool{}
	var discovered []string
	for _, d := range idx.Manifests {
		name := d.Annotations[containerdNameKey]
		if name == "" {
			name = d.Annotations["org.opencontainers.image.ref.name"]
		}
		if name == "" || (!strings.Contains(name, ":") && !strings.Contains(name, "@")) {
			continue
		}
		m, mDesc, mBytes, err := resolveManifestBytes(readMetaBlob, d, platform, 0)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", name, err)
		}
		if m.Config == nil || !ValidSHA256Digest(m.Config.Digest) {
			return nil, fmt.Errorf("%s: invalid config digest", name)
		}
		if _, ok := arc.Blobs[m.Config.Digest]; !ok {
			return nil, fmt.Errorf("%s: image archive lacks config blob %s", name, m.Config.Digest)
		}
		for _, l := range m.Layers {
			if !ValidSHA256Digest(l.Digest) {
				return nil, fmt.Errorf("%s: invalid layer digest %q", name, l.Digest)
			}
			if _, ok := arc.Blobs[l.Digest]; !ok {
				return nil, fmt.Errorf("%s: image archive lacks layer blob %s", name, l.Digest)
			}
			if !seenLayers[l.Digest] {
				seenLayers[l.Digest] = true
				arc.LayerDigests = append(arc.LayerDigests, l.Digest)
			}
		}
		mt := mDesc.MediaType
		if mt == "" {
			mt = "application/vnd.oci.image.manifest.v1+json"
		}
		norm := normalizeRef(name)
		if _, exists := arc.Images[norm]; !exists {
			discovered = append(discovered, norm)
		}
		arc.Images[norm] = OCIImage{
			Ref:               norm,
			ManifestDigest:    mDesc.Digest,
			ManifestMediaType: mt,
			ManifestBytes:     mBytes,
			ConfigDigest:      m.Config.Digest,
			Layers:            slices.Clone(m.Layers),
		}
	}
	if len(arc.Images) == 0 {
		return nil, errors.New("image archive index.json names no images")
	}
	if len(refs) > 0 {
		for _, ref := range refs {
			norm := normalizeRef(ref)
			if _, ok := arc.Images[norm]; !ok {
				return nil, fmt.Errorf("image archive does not contain %s", ref)
			}
			arc.ImageOrder = append(arc.ImageOrder, ref)
		}
	} else {
		arc.ImageOrder = discovered
	}
	return arc, nil
}

// resolveManifestBytes walks nested OCI indexes to the platform image manifest
// and returns the decoded manifest, its descriptor, and its exact raw bytes.
func resolveManifestBytes(blob func(string) ([]byte, error), d ociDescriptor, platform string, depth int) (ociIndex, ociDescriptor, []byte, error) {
	if depth > 4 {
		return ociIndex{}, ociDescriptor{}, nil, errors.New("image index nested too deeply")
	}
	b, err := blob(d.Digest)
	if err != nil {
		return ociIndex{}, ociDescriptor{}, nil, err
	}
	var m ociIndex
	if err := json.Unmarshal(b, &m); err != nil {
		return ociIndex{}, ociDescriptor{}, nil, fmt.Errorf("parse %s: %w", d.Digest, err)
	}
	if m.Config != nil {
		return m, d, b, nil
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
		return ociIndex{}, ociDescriptor{}, nil, fmt.Errorf("found %d manifests for platform %q", len(cands), platformOr(platform, "any"))
	}
	return resolveManifestBytes(blob, cands[0], platform, depth+1)
}

// WritePartialOCIArchive writes a canonical-path OCI Image Layout tar (no ./
// prefix, no manifest.json/repositories) whose index.json points each image
// name straight at its resolved platform manifest, with that manifest, its
// config, and every layer blob not in present. Other platforms and
// attestations of a nested index stay out: `docker save --platform` can list
// them without their blobs, and the Gate requires every referenced blob.
// Layer bytes are streamed from src via io.SectionReader.
func WritePartialOCIArchive(w io.Writer, src io.ReaderAt, arc *OCIArchive, present []string, gzipped bool) error {
	presentSet := make(map[string]bool, len(present))
	for _, d := range present {
		presentSet[d] = true
	}
	type desc struct {
		MediaType   string            `json:"mediaType"`
		Digest      string            `json:"digest"`
		Size        int64             `json:"size"`
		Annotations map[string]string `json:"annotations"`
	}
	var manifests []desc
	var blobOrder []string
	seen := map[string]bool{}
	addBlob := func(d string) {
		if !seen[d] {
			seen[d] = true
			blobOrder = append(blobOrder, d)
		}
	}
	for _, ref := range arc.ImageOrder {
		im, ok := arc.Images[normalizeRef(ref)]
		if !ok {
			return fmt.Errorf("image archive does not contain %s", ref)
		}
		manifests = append(manifests, desc{
			MediaType:   im.ManifestMediaType,
			Digest:      im.ManifestDigest,
			Size:        int64(len(im.ManifestBytes)),
			Annotations: map[string]string{containerdNameKey: qualifyRef(ref)},
		})
		addBlob(im.ManifestDigest)
		addBlob(im.ConfigDigest)
		for _, l := range im.Layers {
			if !presentSet[l.Digest] {
				addBlob(l.Digest)
			}
		}
	}
	indexBytes, err := json.Marshal(map[string]any{
		"schemaVersion": 2,
		"mediaType":     "application/vnd.oci.image.index.v1+json",
		"manifests":     manifests,
	})
	if err != nil {
		return err
	}
	out := w
	var gz *gzip.Writer
	if gzipped {
		gz, _ = gzip.NewWriterLevel(w, gzip.BestSpeed)
		out = gz
	}
	tw := tar.NewWriter(out)
	writeFile := func(name string, b []byte) error {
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
	if err := writeFile("oci-layout", arc.LayoutBytes); err != nil {
		return err
	}
	if err := writeFile("index.json", indexBytes); err != nil {
		return err
	}
	for _, digest := range blobOrder {
		loc, ok := arc.Blobs[digest]
		if !ok {
			return fmt.Errorf("image archive is missing blob %s", digest)
		}
		hex := strings.TrimPrefix(digest, "sha256:")
		if err := tw.WriteHeader(&tar.Header{
			Name:     "blobs/sha256/" + hex,
			Mode:     0o644,
			Size:     loc.Size,
			Typeflag: tar.TypeReg,
		}); err != nil {
			return err
		}
		sr := io.NewSectionReader(src, loc.Offset, loc.Size)
		if _, err := io.Copy(tw, sr); err != nil {
			return err
		}
	}
	if err := tw.Close(); err != nil {
		return err
	}
	if gz != nil {
		return gz.Close()
	}
	return nil
}

// SaveArchiveToFile exports images from local Docker to an uncompressed tar at
// outPath (mode 0600), reusing platform detection from SaveArchive.
func SaveArchiveToFile(ctx context.Context, images []string, platform, outPath string) error {
	return saveArchiveToFileWith(ctx, osExec, images, platform, outPath)
}

func saveArchiveToFileWith(ctx context.Context, execFn Exec, images []string, platform, outPath string) error {
	p := &pusher{o: PushOptions{Images: images, Platform: platform, Exec: execFn}}
	f, err := os.OpenFile(outPath, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	var stderr bytes.Buffer
	err = p.o.Exec(ctx, Command{Argv: p.saveArgv(ctx, images), Stdout: f, Stderr: &stderr})
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return fmt.Errorf("docker save: %w %s", err, strings.TrimSpace(stderr.String()))
	}
	return nil
}
