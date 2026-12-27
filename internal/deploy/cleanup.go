package deploy

import (
	"context"
	"encoding/json"
	"fmt"
	"path"
	"slices"
	"strings"
	"time"

	"github.com/yoho-build/yoho/internal/plan"
	"github.com/yoho-build/yoho/internal/proxy"
	"github.com/yoho-build/yoho/internal/release"
	"github.com/yoho-build/yoho/internal/remote"
	"github.com/yoho-build/yoho/internal/safepath"
)

// removeStaleRoutes deletes Proxy routes of this App Destination whose
// Service is no longer proxied. Failures are warnings: traffic already
// switched.
func (r *runner) removeStaleRoutes(ctx context.Context, plans []servicePlan) {
	r.logf("checking proxy routes")
	// Routes are about to change: repair the Caddy generation explicitly
	// first; List itself only reads.
	if err := proxy.RepairCurrent(ctx, r.h); err != nil {
		r.logf("warning: could not repair the proxy generation: %v", err)
		return
	}
	routes, err := proxy.List(ctx, r.h)
	if err != nil {
		r.logf("warning: could not list proxy routes: %v", err)
		return
	}
	keep := map[string]bool{}
	for _, sp := range plans {
		if sp.proxied() {
			keep[RouteName(r.app, r.dest, sp.Name)] = true
		}
	}
	for _, rt := range StaleRoutes(routes, r.app, r.dest, keep) {
		if o, foreign := routeOwner(ctx, r.h, rt, r.app, r.dest); foreign {
			r.logf("keeping proxy route %s: it routes to %s", rt.Service, o)
			continue
		}
		r.markIrreversible()
		r.logf("removing stale proxy route %s", rt.Service)
		if err := proxy.Remove(ctx, r.h, rt.Service); err != nil {
			r.logf("warning: %v", err)
		}
	}
}

// pruneImages removes local images built for this App (label yoho.app) that
// no retained Release of any of its Destinations references and no container
// uses. Never forced: docker refuses images in use. Errors are warnings.
//
// On Docker's containerd image store (the Docker 29 default) image IDs are
// manifest digests, and `docker image ls` can print the same name twice.
// Images loaded from an unqualified containerd name (apple/container archives
// before the name was rewritten to docker.io/...) are listed as repo:tag but
// `docker image rm repo:tag` returns "No such image". Removing by ID deletes
// that record and its platform child. Untagged rows (<none>) are the dangling
// platform children that listing does show; they are removed by ID too.
func pruneImages(ctx context.Context, r *runner, d *plan.Deploy) {
	PruneImages(ctx, r.h, d.App, r.logf, PruneOptions{})
}

// PruneOptions configures PruneImages. The zero value is the compose
// behaviour: retained Release image refs are read from Release records on
// the Host being pruned.
type PruneOptions struct {
	// Keep is the retained Release image refs, already computed. Swarm
	// computes this once on the manager (Release records exist only there)
	// and passes the same map to every Server. A non-nil Keep skips reading
	// Release records on this Host. Images used by containers on this Host
	// are still kept. Nil means read the records on h.
	Keep map[string]bool
}

// PruneImages is pruneImages for a Host. The compose runtime calls it on
// the Destination's Server. Swarm calls it on every Server, with Keep set
// to the manager's retained Release image refs. logf may be nil.
func PruneImages(ctx context.Context, h remote.Host, app string, logf func(string, ...any), opts PruneOptions) {
	if logf == nil {
		logf = func(string, ...any) {}
	}
	logf("checking unused images")
	out, err := h.Output(ctx, remote.Cmd{Script: imageListScript(app)})
	if err != nil {
		logf("warning: list images: %v", err)
		return
	}
	rows, ok := parseImageRows(out)
	if !ok {
		logf("warning: not pruning images, unreadable image list")
		return
	}
	if len(rows) == 0 {
		return
	}
	keep, err := imageKeepSet(ctx, h, app, opts)
	if err != nil {
		logf("warning: %v", err)
		return
	}
	used, err := h.Output(ctx, remote.Cmd{Script: "docker ps -a --format '{{.Image}}'"})
	if err != nil {
		logf("warning: list containers: %v", err)
		return
	}
	for _, im := range lines(used) {
		keep[canonicalImageRef(im)] = true
		keep[im] = true
	}
	var removed []string
	for _, rm := range selectImageRemovals(rows, keep) {
		if err := h.Run(ctx, remote.Cmd{Script: imageRmScript(rm.Target)}); err != nil {
			logf("warning: could not remove image %s (in use?)", rm.Name)
			continue
		}
		removed = append(removed, rm.Name)
	}
	if len(removed) > 0 {
		logf("removed %d old image(s): %s", len(removed), strings.Join(removed, ", "))
	}
}

// imageKeepSet is the retained-Release half of the keep set. A precomputed
// Keep is copied so later container refs cannot leak into the caller's map
// or into the next Server that reuses it.
func imageKeepSet(ctx context.Context, h remote.Host, app string, opts PruneOptions) (map[string]bool, error) {
	if opts.Keep != nil {
		keep := make(map[string]bool, len(opts.Keep))
		for ref, held := range opts.Keep {
			if held {
				keep[canonicalImageRef(ref)] = true
			}
		}
		return keep, nil
	}
	return RetainedImageRefs(ctx, h, app)
}

// AppDirMigratingError means an App directory of another Destination is
// being moved (app_dir), so the retained-Release scan could be incomplete.
// Image pruning is skipped; the deploy itself still succeeds.
type AppDirMigratingError struct{ Detail string }

func (e *AppDirMigratingError) Error() string {
	return "not pruning images: " + e.Detail + "; pruning resumes on a later deploy"
}

// migratingLine starts the scan output when pruning must be skipped.
const migratingLine = "yoho-appdir-migrating"

// RetainedImageRefs returns image refs referenced by retained Release
// records of app on h. Release directories are already pruned, so only
// retained records remain. Keys are canonical image refs. The map is
// non-nil when err is nil.
//
// The glob follows canonical App directory symlinks (app_dir). The scan
// holds the App gate (<root>/appdirs/<app>/app.gate) so no migration moves a
// Destination's Releases mid-scan. When the gate stays held or any
// Destination has a migration journal, it returns *AppDirMigratingError
// instead of a partial keep set.
func RetainedImageRefs(ctx context.Context, h remote.Host, app string) (map[string]bool, error) {
	appRoot := path.Join(release.Root, "apps", app)
	appMeta := path.Join(release.AppDirsDir(), app)
	gate := safepath.AppGateDir(app)
	info, _ := json.Marshal(LockInfo{Performer: "yoho", Command: "image retention scan", Time: time.Now().UTC()})
	script := "set -eu\numask 077\n" + safepath.Gate() +
		"yoho_gate_info=" + remote.Quote(string(info)) + "\n" +
		"mkdir -p " + remote.Quote(path.Join(appMeta, "d")) + "\n" +
		"yoho_gate_take " + remote.Quote(gate) + " || { [ \"$?\" -eq 1 ] || exit 1; printf '%s\\t%s\\n' " + migratingLine + " " + remote.Quote("the App gate "+gate+" is held (an app_dir migration is running)") + "; exit 0; }\n" +
		"for j in " + remote.Quote(appMeta) + "/d/*/migrate.json; do if [ -e \"$j\" ] || [ -L \"$j\" ]; then d=${j%/migrate.json}; printf '%s\\tDestination %s is moving its App directory (app_dir)\\n' " + migratingLine + " \"${d##*/}\"; exit 0; fi; done\n" +
		"for f in " + remote.Quote(appRoot) + "/*/releases/*/release.json; do [ -f \"$f\" ] && cat \"$f\"; done; true"
	rels, err := h.Output(ctx, remote.Cmd{Script: script})
	if err != nil {
		return nil, fmt.Errorf("list releases: %w", err)
	}
	if detail, ok := strings.CutPrefix(rels, migratingLine+"\t"); ok {
		detail, _, _ = strings.Cut(detail, "\n")
		return nil, &AppDirMigratingError{Detail: detail}
	}
	keep := map[string]bool{}
	dec := json.NewDecoder(strings.NewReader(rels))
	for dec.More() {
		var rel release.Release
		if err := dec.Decode(&rel); err != nil {
			return nil, fmt.Errorf("not pruning images, unreadable release record: %w", err)
		}
		for _, im := range rel.Images {
			keep[canonicalImageRef(im)] = true
		}
		// The tag may have moved since (see Release.ImageIDs); keep the
		// image the Release ran so rollback can re-tag it.
		for _, id := range rel.ImageIDs {
			keep[id] = true
		}
	}
	return keep, nil
}

// imageListScript lists this App's images, including dangling ones (-a).
// Columns: ID, repository, tag, container count. IDs are not truncated:
// containerd image IDs are the manifest digest, and a short ID can collide
// with a name lookup (`docker image rm <short>` -> "<short>:latest").
func imageListScript(app string) string {
	return "docker image ls -a --no-trunc --filter " + remote.Quote("label="+LabelApp+"="+app) +
		` --format '{{.ID}}|{{.Repository}}|{{.Tag}}|{{.Containers}}'`
}

// imageRmScript removes one image by ID or, for a blank-ID row, by ref.
// It is not --force / -f: docker refuses an image a container still uses.
func imageRmScript(target string) string {
	return "docker image rm " + remote.Quote(target) + " >/dev/null 2>&1"
}

// imageRow is one `docker image ls` row.
type imageRow struct {
	ID         string
	Repo       string
	Tag        string
	Containers string
}

// imageRemoval is one `docker image rm` invocation.
type imageRemoval struct {
	Target string // ID, or a ref when the row has no ID
	Name   string // human name for the log
}

// parseImageRows parses imageListScript output. ok is false when a line is
// not four pipe-separated fields: pruning nothing is safer than guessing.
func parseImageRows(out string) ([]imageRow, bool) {
	var rows []imageRow
	for _, l := range lines(out) {
		parts := strings.Split(l, "|")
		if len(parts) != 4 {
			return nil, false
		}
		rows = append(rows, imageRow{ID: parts[0], Repo: parts[1], Tag: parts[2], Containers: parts[3]})
	}
	return rows, true
}

// selectImageRemovals returns images to remove, one per ID. A row is kept
// when its ref or ID is in keep, or when docker reports a container using it.
// Duplicate rows (containerd lists some names twice) collapse to one removal.
// Untagged platform children (repository and tag `<none>`) are removed by ID.
// A row with an empty ID is removed by ref only when that ref is not kept
// and no listed ID already covers it.
func selectImageRemovals(rows []imageRow, keep map[string]bool) []imageRemoval {
	type group struct {
		id    string
		names []string
		hold  bool
	}
	order := []string{}
	byID := map[string]*group{}
	var blanks []imageRow
	for _, row := range rows {
		ref := row.ref()
		held := row.inUse() || (ref != "" && keep[ref]) || (row.ID != "" && (keep[row.ID] || keep[canonicalImageRef(row.ID)]))
		if row.ID == "" || row.ID == "<none>" {
			if !held {
				blanks = append(blanks, row)
			}
			continue
		}
		g := byID[row.ID]
		if g == nil {
			g = &group{id: row.ID}
			byID[row.ID] = g
			order = append(order, row.ID)
		}
		if held {
			g.hold = true
		}
		if ref != "" && !slices.Contains(g.names, ref) {
			g.names = append(g.names, ref)
		}
	}
	var out []imageRemoval
	seenRef := map[string]bool{}
	for _, id := range order {
		g := byID[id]
		if g.hold {
			for _, n := range g.names {
				seenRef[n] = true
			}
			continue
		}
		slices.Sort(g.names)
		name := id
		if len(g.names) > 0 {
			name = strings.Join(g.names, ", ")
			for _, n := range g.names {
				seenRef[n] = true
			}
		}
		out = append(out, imageRemoval{Target: id, Name: name})
	}
	for _, row := range blanks {
		ref := row.ref()
		if ref == "" || seenRef[ref] || keep[ref] {
			continue
		}
		seenRef[ref] = true
		out = append(out, imageRemoval{Target: ref, Name: ref})
	}
	slices.SortFunc(out, func(a, b imageRemoval) int { return strings.Compare(a.Name, b.Name) })
	return out
}

func (r imageRow) ref() string {
	if r.Repo == "" || r.Repo == "<none>" || r.Tag == "" || r.Tag == "<none>" {
		return ""
	}
	return canonicalImageRef(r.Repo + ":" + r.Tag)
}

func (r imageRow) inUse() bool {
	switch r.Containers {
	case "", "0", "<none>":
		return false
	default:
		return true
	}
}

// canonicalImageRef strips the digest and Docker Hub's implicit prefixes so
// a Release record (yoho/app:v1) matches a containerd listing
// (docker.io/yoho/app:v1) and a Swarm container (yoho/app:v1@sha256:...).
func canonicalImageRef(ref string) string {
	ref = strings.TrimSpace(ref)
	if i := strings.Index(ref, "@"); i >= 0 {
		ref = ref[:i]
	}
	ref = strings.TrimPrefix(ref, "docker.io/library/")
	ref = strings.TrimPrefix(ref, "docker.io/")
	return ref
}
