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

	"github.com/yoho-build/yoho/internal/release"
	"github.com/yoho-build/yoho/internal/remote"
)

// heldRef names the bounded extra tag that keeps an image alive while a deploy
// moves the Version tag. Bounded to <= 35 chars so 128-char Versions stay well
// within Docker's 128-character tag limit, and scoped by token when non-empty
// so concurrent or interrupted attempts never remove each other's holds.
func heldRef(ref, token string) string { return BoundedTag(ref, "hold", token) }

// HoldVersionImages gives the images the Version's deployed Release records
// a second tag, before Build and Ship overwrite the Version tags. It returns:
//   - drop: removes the created hold tags (call only after commit or confirmed
//     RestoreVersionImages, or after a pre-tag refusal)
//   - uncertain: true when a mutating `docker tag` failed non-zero (leaving an
//     uncertain writer marker on GuardedHost, so callers must retain the pin
//     and partial holds for operator inspection)
//   - err: non-nil when holding a recoverable Version's image failed (aborting
//     before shipping replaces the tag).
func HoldVersionImages(ctx context.Context, h remote.Host, out io.Writer, server, app, dest, version, token string) (drop func(remote.Host), uncertain bool, err error) {
	prev, rerr := readRelease(ctx, h, path.Join(release.Dir(app, dest, version), "release.json"))
	if rerr != nil {
		if errors.Is(rerr, os.ErrNotExist) {
			return func(remote.Host) {}, false, nil
		}
		// Read-only failure before any docker tag ran: safe to unpin (uncertain=false).
		return func(remote.Host) {}, false, fmt.Errorf("hold images for Release %s on %s: %w", version, server, rerr)
	}
	return HoldReleaseImages(ctx, h, out, server, app, dest, version, token, prev)
}

// HoldReleaseImages is HoldVersionImages using an already read Release record
// (for Swarm workers, where release.json lives only on the manager).
func HoldReleaseImages(ctx context.Context, h remote.Host, out io.Writer, server, app, dest, version, token string, prev *release.Release) (drop func(remote.Host), uncertain bool, err error) {
	r := &runner{h: h, out: out, server: server, app: app, dest: dest}
	if prev == nil || prev.Status != "deployed" || len(prev.ImageIDs) == 0 {
		return func(remote.Host) {}, false, nil
	}
	var held []string
	dropFn := func(target remote.Host) {
		if target == nil {
			target = h
		}
		ctx := context.WithoutCancel(ctx)
		for _, ref := range held {
			_ = target.Run(ctx, remote.Cmd{Script: "docker image rm " + remote.Quote(ref) + " >/dev/null 2>&1 || true"})
		}
	}
	for _, svc := range sortedKeys(prev.ImageIDs) {
		ref, id := prev.Images[svc], prev.ImageIDs[svc]
		if ref == "" || strings.Contains(ref, "@") || (prev.Built != nil && !slices.Contains(prev.Built, svc)) || !r.yohoImage(ref, svc, version) {
			continue
		}
		// Inspect read-only first so transient Docker daemon errors are never
		// mistaken for a missing image and never let shipping overwrite the last tag.
		curOut, ierr := h.Output(ctx, remote.Cmd{
			Script:   "docker image inspect -f '{{.Id}}' " + remote.Quote(ref),
			ReadOnly: true,
		})
		if ierr != nil {
			var ee *remote.ExitError
			if errors.As(ierr, &ee) && (strings.Contains(ee.Stderr, "No such image") || strings.Contains(ee.Stderr, "No such object")) {
				continue
			}
			// Inspect failed transiently before any docker tag ran: abort pre-tag (uncertain=false).
			return dropFn, false, fmt.Errorf("inspect image %s before hold on %s: %w", ref, server, ierr)
		}
		if strings.TrimSpace(curOut) != id {
			continue
		}
		target := heldRef(ref, token)
		if runErr := h.Run(ctx, remote.Cmd{Script: "docker tag " + remote.QuoteArgs(ref, target) + " >/dev/null"}); runErr != nil {
			var ll *LockLostError
			if errors.As(runErr, &ll) {
				// Refused by GuardedHost before docker tag ran: no uncertain writer marker.
				return dropFn, false, runErr
			}
			// Mutating `docker tag` failed non-zero: GuardedHost retained writers/$$.
			return dropFn, true, fmt.Errorf("hold image %s on %s: %w", ref, server, runErr)
		}
		held = append(held, target)
	}
	return dropFn, false, nil
}
