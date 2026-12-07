package duplicates

import (
	"context"
	"errors"
	"fmt"
	"os"

	"github.com/spf13/afero"
)

// verification is the result of re-checking one preview Entry against the live
// filesystem immediately before a decision.
type verification struct {
	ok     bool
	reason string
	err    error
}

// Confirm executes a confirmed deletion plan. For every group it first
// re-verifies the designated keeper (so a group whose retained copy vanished
// or changed is left completely untouched), then re-verifies each deletion
// target — identity, size and full digest — and only calls Remove when every
// check passes. Per-file failures are collected in Result; the batch never
// aborts early.
//
// The report must be the exact value returned by a prior Scan (or a report
// echoed by a client that received it from the scan endpoint). opts.Keep maps
// group IDs to the path to retain; groups absent from the map retain
// Report.Groups[*].SuggestedKeeper.
func Confirm(ctx context.Context, fsys afero.Fs, report *Report, opts ConfirmOptions) (*Result, error) {
	if report == nil {
		return nil, fmt.Errorf("%w: nil report", ErrInvalidPlan)
	}
	if fsys == nil {
		return nil, fmt.Errorf("%w: nil filesystem", ErrInvalidPlan)
	}

	result := &Result{}

	for _, g := range report.Groups {
		if err := ctx.Err(); err != nil {
			return result, err
		}

		keeperPath := opts.Keep[g.ID]
		if keeperPath == "" {
			keeperPath = g.SuggestedKeeper
		}
		keeper := entryByPath(g, keeperPath)
		if keeper == nil {
			return result, fmt.Errorf("%w: group %s keeper %q is not a member of the previewed group", ErrInvalidPlan, g.ID, keeperPath)
		}

		gr := GroupResult{GroupID: g.ID, Digest: g.Digest, Keeper: keeperPath}

		// Re-verify the retained copy first. If it is no longer the exact
		// previewed content, deleting the other members could leave the user
		// with zero correct copies, so hold the whole group.
		kv := verifyEntry(ctx, fsys, report.Algorithm, keeper, opts)
		if !kv.ok {
			gr.KeeperVerified = false
			gr.Blocked = true
			gr.BlockReason = keeperBlockReason(kv.reason)
			for _, e := range g.Entries {
				if e.Path == keeperPath {
					continue
				}
				gr.Items = append(gr.Items, ItemResult{
					GroupID: g.ID, Path: e.Path, Size: e.Size,
					Status: StatusSkipped, Reason: gr.BlockReason,
				})
				result.SkippedCount++
			}
			result.Groups = append(result.Groups, gr)
			continue
		}
		gr.KeeperVerified = true

		for _, e := range g.Entries {
			if e.Path == keeperPath {
				continue
			}
			if err := ctx.Err(); err != nil {
				return result, err
			}

			if opts.BeforeVerify != nil {
				opts.BeforeVerify(g.ID, e)
			}

			v := verifyEntry(ctx, fsys, report.Algorithm, e, opts)
			if !v.ok {
				gr.Items = append(gr.Items, ItemResult{
					GroupID: g.ID, Path: e.Path, Size: e.Size,
					Status: StatusSkipped, Reason: v.reason, Error: errorText(v.err),
				})
				result.SkippedCount++
				continue
			}

			// All checks passed on the current path. Remove only the single
			// regular file (never RemoveAll): if the path was swapped for a
			// directory in the remaining instant, Remove fails rather than
			// recursively deleting a replacement tree.
			remove := fsys.Remove
			if opts.Remove != nil {
				remove = opts.Remove
			}
			if err := remove(e.Path); err != nil {
				gr.Items = append(gr.Items, ItemResult{
					GroupID: g.ID, Path: e.Path, Size: e.Size,
					Status: StatusFailed, Reason: ReasonDeleteFailed, Error: err.Error(),
				})
				result.FailedCount++
				continue
			}

			gr.Items = append(gr.Items, ItemResult{
				GroupID: g.ID, Path: e.Path, Size: e.Size,
				Status: StatusDeleted, FreedBytes: e.Snapshot.Size,
			})
			result.DeletedCount++
			result.FreedBytes += e.Snapshot.Size
		}

		result.Groups = append(result.Groups, gr)
	}

	return result, nil
}

// verifyEntry re-stats, re-checks authorization and recomputes the digest of
// e against its preview Snapshot. It performs no mutation.
func verifyEntry(ctx context.Context, fsys afero.Fs, algo string, e *Entry, opts ConfirmOptions) verification {
	if opts.Checker != nil && !opts.Checker.Check(e.Path) {
		return verification{ok: false, reason: ReasonRuleDenied}
	}
	if opts.CanDelete != nil && !opts.CanDelete(e.Path) {
		return verification{ok: false, reason: ReasonNotAuthorized}
	}

	info, err := lstatIfPossible(fsys, e.Path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return verification{ok: false, reason: ReasonMissing, err: err}
		}
		return verification{ok: false, reason: ReasonVerifyFailed, err: err}
	}
	if !info.Mode().IsRegular() {
		return verification{ok: false, reason: ReasonNotRegular}
	}

	// Identity first: a replacement via rename creates a fresh inode even if
	// the bytes happen to be identical.
	if !sameIdentity(e.Snapshot, info) {
		return verification{ok: false, reason: ReasonIdentityChanged}
	}
	if info.Size() != e.Snapshot.Size {
		return verification{ok: false, reason: ReasonIdentityChanged}
	}

	// Full-content digest is the final gate against in-place modification
	// (same inode, changed bytes).
	digest, _, err := hashFile(ctx, fsys, e.Path, algo)
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return verification{ok: false, reason: ReasonVerifyFailed, err: err}
		}
		return verification{ok: false, reason: ReasonVerifyFailed, err: err}
	}
	if digest != e.Snapshot.Digest {
		return verification{ok: false, reason: ReasonDigestChanged}
	}

	return verification{ok: true}
}

func entryByPath(g *Group, p string) *Entry {
	for _, e := range g.Entries {
		if e.Path == p {
			return e
		}
	}
	return nil
}

// keeperBlockReason maps a keeper verification failure to the group-block
// reason reported for every held target.
func keeperBlockReason(reason string) string {
	switch reason {
	case ReasonMissing:
		return ReasonKeeperMissing
	case ReasonRuleDenied:
		return ReasonKeeperRuleDenied
	case ReasonIdentityChanged, ReasonDigestChanged, ReasonNotRegular:
		return ReasonKeeperChanged
	default:
		return ReasonKeeperChanged
	}
}

func errorText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}
