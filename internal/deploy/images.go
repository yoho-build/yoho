package deploy

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"slices"
	"strings"

	"github.com/yoho-build/yoho/internal/build"
	"github.com/yoho-build/yoho/internal/release"
	"github.com/yoho-build/yoho/internal/remote"
)

// TagImageIDs returns Service -> local image ID for the given Service -> ref
// map. Runtimes without compose containers (Swarm) use it to record
// Release.ImageIDs.
func TagImageIDs(ctx context.Context, h remote.Host, images map[string]string) map[string]string {
	return imageIDs(ctx, h, "", images)
}

// RestoreVersionImages undoes what a failed deploy did to the Version's image
// tags. Build and Ship name images yoho/<app>-<destination>-<service>:<version>
// before the Release is recorded, so a failed attempt of a Version that
// already has a deployed record leaves those tags on the new build while the
// record (and the containers it started) still name the old image ID. This
// re-points each Yoho-built tag at the ID in that record. It is a no-op
// without a deployed record or when the tags already match, runs without
// ctx's cancellation (Ctrl-C), and only warns on failure: the original
// failure is what the caller reports.
// RestoreVersionImages returns true when no restore was needed or every
// recorded Yoho-built tag was confirmed restored; false on read or retag failure
// (including *LockLostError) so callers retain hold tags and commit pins.
func RestoreVersionImages(ctx context.Context, h remote.Host, out io.Writer, server, app, dest, version string) bool {
	ctx = context.WithoutCancel(ctx)
	r := &runner{h: h, out: out, server: server, app: app, dest: dest}
	prev, err := readRelease(ctx, h, path.Join(release.Dir(app, dest, version), "release.json"))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return true
		}
		r.logf("warning: could not read Release %s to restore image tags: %v", version, err)
		return false
	}
	if prev == nil || prev.Status != "deployed" || len(prev.ImageIDs) == 0 {
		return true
	}
	return RestoreReleaseImages(ctx, h, out, server, app, dest, version, prev)
}

// RestoreReleaseImages re-points Yoho-built image tags on h using an already
// read Release record (for Swarm workers, where release.json lives only on the
// manager).
func RestoreReleaseImages(ctx context.Context, h remote.Host, out io.Writer, server, app, dest, version string, prev *release.Release) bool {
	if prev == nil || prev.Status != "deployed" || len(prev.ImageIDs) == 0 {
		return true
	}
	ctx = context.WithoutCancel(ctx)
	r := &runner{h: h, out: out, server: server, app: app, dest: dest}
	if err := r.pinImages(ctx, prev.Images, prev.ImageIDs, prev.Built, version); err != nil {
		r.logf("warning: could not restore the image tags of Release %s after the failed deploy: %v", version, err)
		return false
	}
	return true
}

// imageIDs returns Service -> local image ID for images, as the deployed
// containers run them. Builds happen before the Destination lock, so a
// concurrent build of the same Version can re-point the tag between cutover
// and this read; the containers' .Image is what this Release actually runs.
// Only Services without a container (none created) fall back to the tag.
// IDs that cannot be read are left out (best effort: the Release still
// records its refs).
func imageIDs(ctx context.Context, h remote.Host, project string, images map[string]string) map[string]string {
	running := containerImageIDs(ctx, h, project)
	out := map[string]string{}
	for _, svc := range sortedKeys(images) {
		if id, ok := running[svc]; ok {
			out[svc] = id
			continue
		}
		id, err := h.Output(ctx, remote.Cmd{Script: imageIDScript(images[svc]), ReadOnly: true})
		if id = strings.TrimSpace(id); err == nil && strings.HasPrefix(id, "sha256:") {
			out[svc] = id
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// containerImageIDs returns compose Service -> image ID of the project's
// containers: a running container's when there is one, else the newest.
func containerImageIDs(ctx context.Context, h remote.Host, project string) map[string]string {
	script := "ids=$(docker ps -aq --filter " + remote.Quote("label=com.docker.compose.project="+project) + ")\n" +
		`[ -z "$ids" ] || docker inspect -f '{{index .Config.Labels "com.docker.compose.service"}} {{.State.Running}} {{.Image}}' $ids`
	out, err := h.Output(ctx, remote.Cmd{Script: script, ReadOnly: true})
	if err != nil {
		return nil
	}
	ids := map[string]string{}
	runningSeen := map[string]bool{}
	// docker ps lists newest first and inspect keeps that order.
	for line := range strings.Lines(out) {
		f := strings.Fields(line)
		if len(f) != 3 || !strings.HasPrefix(f[2], "sha256:") {
			continue
		}
		svc, running, id := f[0], f[1] == "true", f[2]
		if runningSeen[svc] {
			continue
		}
		if _, ok := ids[svc]; !ok || running {
			ids[svc] = id
			runningSeen[svc] = running
		}
	}
	return ids
}

func imageIDScript(ref string) string {
	return "docker image inspect -f '{{.Id}}' " + remote.Quote(ref) + " 2>/dev/null || true"
}

// pinImages makes a rolled-back Release run the exact images it ran before.
// The compiled compose names images by tag, and tags move: the same Version
// built again for the same Destination, or a rebuild, re-points
// yoho/<app>-<destination>-<service>:<version> (Releases deployed before the
// Destination joined the tag record yoho/<app>-<service>:<version>). For
// Yoho-built images (exactly those names, see yohoImage) the tag is pointed
// back at the recorded ID; rollback fails if that image is gone. On the containerd image
// store an overwritten multi-manifest (buildx) image survives only as a
// dangling record with another ID, so the re-tag can fail there; failing
// beats running another build. Other images (postgres:17, even deployed with
// --version 17) are not Yoho's to retag; a moved tag is only a warning.
func (r *runner) pinImages(ctx context.Context, images, ids map[string]string, built []string, version string) error {
	for _, svc := range sortedKeys(ids) {
		ref, id := images[svc], ids[svc]
		if ref == "" || strings.Contains(ref, "@") {
			continue // pinned by digest already
		}
		cur, err := r.h.Output(ctx, remote.Cmd{Script: imageIDScript(ref), ReadOnly: true})
		if err != nil {
			return fmt.Errorf("inspect image %s: %w", ref, err)
		}
		if strings.TrimSpace(cur) == id {
			continue
		}
		// built == nil is a record from before Release.Built: name shape only.
		if (built != nil && !slices.Contains(built, svc)) || !r.yohoImage(ref, svc, version) {
			r.logf("warning: %s now points at a different image than when %s was deployed; rolling back with the current one", ref, version)
			continue
		}
		r.logf("re-tagging %s to the image Release %s ran (%s)", ref, version, shortID(id))
		script := "set -e\ndocker image inspect " + remote.Quote(id) + " >/dev/null 2>&1 || { echo " + remote.Quote("image "+id+" is gone") + " >&2; exit 1; }\n" +
			"docker tag " + remote.QuoteArgs(id, ref)
		if err := r.h.Run(ctx, remote.Cmd{Script: script}); err != nil {
			return fmt.Errorf("release %s: cannot restore image %s for %s: the tag names another build (the same Version deployed to another Destination, or a rebuild) and the recorded image %s no longer exists on the Server; deploy that commit again instead: %w", version, ref, svc, shortID(id), err)
		}
	}
	return nil
}

// yohoImage reports whether ref is an image Yoho built for svc at version,
// whatever Registry or prefix it carried when the Release was deployed: the
// last path component is the per-Destination or legacy <app>-<service> name
// from build.ImageName and the tag is the Release Version. A tag alone is
// not enough: postgres:17 deployed as Version 17 is a shared third-party tag.
func (r *runner) yohoImage(ref, svc, version string) bool {
	// Strip a digest, then split the tag off the last component.
	if i := strings.Index(ref, "@"); i >= 0 {
		return false
	}
	slash := strings.LastIndex(ref, "/")
	colon := strings.LastIndex(ref, ":")
	if colon <= slash || ref[colon+1:] != strings.ToLower(version) {
		return false
	}
	repo := ref[slash+1 : colon]
	for _, dest := range []string{r.dest, ""} {
		want := build.ImageName(nil, r.app, dest, svc, version)
		want = want[strings.LastIndex(want, "/")+1 : strings.LastIndex(want, ":")]
		if repo == want {
			return true
		}
	}
	return false
}

func shortID(id string) string {
	id = strings.TrimPrefix(id, "sha256:")
	if len(id) > 12 {
		id = id[:12]
	}
	return id
}

// BuiltServices returns the Services of built that have a deployed image,
// sorted and never nil (an empty list means "built nothing", unlike the
// absent field of older Release records).
func BuiltServices(built []string, images map[string]string) []string {
	out := []string{}
	for _, s := range built {
		if images[s] != "" {
			out = append(out, s)
		}
	}
	slices.Sort(out)
	return out
}
