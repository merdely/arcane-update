package engine

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"src.erdely.in/mike/arcane-update/internal/arcane"
	"src.erdely.in/mike/arcane-update/internal/imageref"
)

// imageID is the ID of the local image tagged ref ("" if there is none). Arcane's image
// search doesn't match full references (docker.io/postgres:19-alpine finds nothing), so
// the agent's whole image list is read and matched here instead.
func (e *Engine) imageID(ctx context.Context, eid, ref string) string {
	imgs, err := e.images(ctx, eid)
	if err != nil {
		return ""
	}
	for _, im := range imgs {
		for _, t := range im.RepoTags {
			if imageref.Equal(t, ref) {
				return im.ID
			}
		}
		if im.Repo != "" && im.Tag != "" && imageref.Equal(im.Repo+":"+im.Tag, ref) {
			return im.ID
		}
	}
	return ""
}

// images lists the agent's local images: from the snapshot taken for discovery when
// there is one (nothing pulls or tags images then), otherwise fresh, since updates,
// pulls and patches move tags.
func (e *Engine) images(ctx context.Context, eid string) ([]arcane.Image, error) {
	e.mu.Lock()
	imgs, ok := e.imgSnap[eid]
	e.mu.Unlock()
	if ok {
		return imgs, nil
	}
	return e.C.Images(ctx, eid, "")
}

// snapshotImages caches the agent's image list until the returned func is called.
func (e *Engine) snapshotImages(ctx context.Context, eid string) func() {
	imgs, err := e.C.Images(ctx, eid, "")
	if err != nil {
		return func() {}
	}
	e.mu.Lock()
	e.imgSnap[eid] = imgs
	e.mu.Unlock()
	return func() {
		e.mu.Lock()
		delete(e.imgSnap, eid)
		e.mu.Unlock()
	}
}

// patchRecords lists completed patches that produced pref, newest first (server order:
// createdAt strings mix UTC and local offsets, so they aren't re-sorted here). Arcane's
// search finds history older than the newest page of all images' patches.
func (e *Engine) patchRecords(ctx context.Context, eid, pref string) []arcane.PatchRecord {
	if !e.patchAPI {
		return nil
	}
	recs, err := e.C.Patches(ctx, eid, imageref.Name(pref), 50)
	if err != nil {
		return nil
	}
	var out []arcane.PatchRecord
	for _, r := range recs {
		if strings.EqualFold(r.Status, "completed") && imageref.Equal(r.PatchedRef, pref) {
			out = append(out, r)
		}
	}
	return out
}

// patchedFrom says whether the current -patched tag pref was built from upstream image
// up (an image ID or registry digest): "yes", "no", or "unknown" (no patch history).
// Arcane often leaves patchedImageId empty, so the newest completed patch for the tag
// is taken as what the tag holds.
func (e *Engine) patchedFrom(ctx context.Context, eid, pref, up string) string {
	recs := e.patchRecords(ctx, eid, pref)
	if len(recs) == 0 {
		return "unknown"
	}
	r := recs[0]
	digest := r.OriginalDigest
	if i := strings.Index(digest, "@"); i >= 0 {
		digest = digest[i+1:]
	}
	if r.OriginalImageID == "" && digest == "" {
		return "unknown"
	}
	if up != "" && (up == r.OriginalImageID || up == digest) {
		return "yes"
	}
	return "no"
}

// unknownFixable marks a fixable count that couldn't be determined.
const unknownFixable = -1

func fxNote(n int) string {
	if n == unknownFixable {
		return "an unknown number of fixable vulns"
	}
	return fmt.Sprintf("%d fixable vuln(s)", n)
}

// scanFixable scans a freshly pulled image and returns how many vulns Copacetic can fix:
// Arcane's fixableCount rule (class os-pkgs with a fixed version), minus ignored ones.
func (e *Engine) scanFixable(ctx context.Context, eid, en, ref, iid string) int {
	var sum arcane.ScanSummary
	err := e.UI.Step(ctx, fmt.Sprintf("[%s] scanning %s for vulnerabilities…", en, ref), func(ctx context.Context) error {
		_ = e.C.Scan(ctx, eid, iid) // may run synchronously or just start the scan
		return e.poll(ctx, e.Opt.ScanTimeout, func() (bool, error) {
			s, err := e.C.ScanSummary(ctx, eid, iid)
			if err != nil {
				return false, nil
			}
			if s.ImageID != "" && s.ImageID != iid {
				return false, nil // an older image's summary
			}
			switch strings.ToLower(s.Status) {
			case "completed", "complete", "success", "succeeded", "done":
				sum = s
				return true, nil
			case "failed", "error":
				return false, errors.New(cmpOr(s.Error, "scan failed"))
			}
			return false, nil
		})
	})
	if err != nil {
		e.warn("[%s] scan of %s didn't complete cleanly: %s", en, ref, errText(err, 120))
		return unknownFixable
	}
	if sum.Summary != nil && sum.Summary.Total == 0 {
		return 0
	}
	vs, err := e.C.Vulnerabilities(ctx, eid, iid, e.Opt.Severity)
	if err != nil {
		return unknownFixable
	}
	if len(vs) == 0 {
		if e.Opt.Severity != "" {
			return 0
		}
		return unknownFixable
	}
	if !slices.ContainsFunc(vs, func(v arcane.Vulnerability) bool { return v.Class != "" }) {
		return unknownFixable
	}
	n := 0
	for _, v := range vs {
		if v.Class == "os-pkgs" && strings.TrimSpace(v.FixedVersion) != "" && !v.Ignored {
			n++
		}
	}
	return n
}

// poll calls f every PollInterval until it reports done or an error, or timeout passes.
func (e *Engine) poll(ctx context.Context, timeout time.Duration, f func() (bool, error)) error {
	end := time.Now().Add(timeout)
	for {
		done, err := f()
		if err != nil || done {
			return err
		}
		if time.Now().After(end) {
			return errors.New("timed out")
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(e.Opt.PollInterval):
		}
	}
}

func cmpOr(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// patchResult is what runPatch learned.
type patchResult struct {
	rec arcane.PatchRecord
	err string // why it failed ("" = a new patched image was built)
}

func (p patchResult) pkgsNote() string {
	if p.rec.PackagesUpdated == nil {
		return ""
	}
	return fmt.Sprintf("%d package(s) updated", *p.rec.PackagesUpdated)
}

// runPatch Copacetic-patches image iid (tagged ref) into pref.
func (e *Engine) runPatch(ctx context.Context, eid, en, ref, iid, pref string) patchResult {
	preP := e.imageID(ctx, eid, pref)
	old := map[string]bool{}
	if recs, err := e.C.Patches(ctx, eid, imageref.Name(ref), 100); err == nil {
		for _, r := range recs {
			old[r.ID] = true
		}
	}
	// scanId → "report" mode: patch exactly the packages the scan flagged (what the UI
	// does); without a stored report fall back to updating all outdated OS packages.
	start, err := e.C.Patch(ctx, eid, iid, arcane.PatchOptions{ScanID: iid, Suffix: e.Opt.Suffix})
	if err != nil {
		var err2 error
		if start, err2 = e.C.Patch(ctx, eid, iid, arcane.PatchOptions{Suffix: e.Opt.Suffix}); err2 != nil {
			return patchResult{err: errText(err2, 200)}
		}
	}
	var rec arcane.PatchRecord
	werr := e.UI.Step(ctx, fmt.Sprintf("[%s] patching %s with Copacetic (this can take a while)…", en, ref), func(ctx context.Context) error {
		return e.poll(ctx, e.Opt.PatchTimeout, func() (bool, error) {
			recs, err := e.C.Patches(ctx, eid, imageref.Name(ref), 100)
			if err != nil {
				return false, nil
			}
			var found *arcane.PatchRecord
			for i := range recs {
				r := &recs[i]
				if start.ID != "" && r.ID == start.ID {
					found = r
					break
				}
				if found == nil && !old[r.ID] && (imageref.Equal(r.OriginalRef, ref) || imageref.Equal(r.PatchedRef, pref) || r.OriginalImageID == iid) {
					found = r
				}
			}
			if found == nil {
				// record not visible (paging/order): the -patched tag moving means it finished
				if now := e.imageID(ctx, eid, pref); now != "" && now != preP {
					rec = arcane.PatchRecord{Status: "completed"}
					return true, nil
				}
				return false, nil
			}
			rec = *found
			switch strings.ToLower(rec.Status) {
			case "completed", "complete", "success", "succeeded":
				return true, nil
			case "failed", "error", "cancelled", "canceled":
				return true, nil
			}
			return false, nil
		})
	})
	if werr != nil && rec.Status == "" {
		rec.Status = "timeout"
	}
	postP := e.imageID(ctx, eid, pref)
	st := strings.ToLower(rec.Status)
	if (st == "completed" || st == "complete" || st == "success" || st == "succeeded") && postP != "" && postP != preP {
		return patchResult{rec: rec}
	}
	msg := ""
	if rec.Error != nil {
		msg = *rec.Error
	}
	if msg == "" {
		msg = fmt.Sprintf("status '%s'", cmpOr(rec.Status, "unknown"))
	}
	if postP != "" && postP == preP {
		msg += ", and " + pref + " was not rebuilt"
	}
	return patchResult{rec: rec, err: msg}
}
