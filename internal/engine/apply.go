package engine

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"src.erdely.in/mike/arcane-update/internal/arcane"
	"src.erdely.in/mike/arcane-update/internal/compose"
	"src.erdely.in/mike/arcane-update/internal/imageref"
)

// Apply updates the given candidates: regular images first, then patched ones, Arcane's
// own image dead last. Each pass ends with one deploy per changed project.
func (e *Engine) Apply(ctx context.Context, cands []Candidate) {
	for _, pass := range []string{"regular", "patched", "self"} {
		for _, c := range cands {
			if ctx.Err() != nil {
				e.flushDeploys(ctx) // records what was queued but not deployed
				return
			}
			if IsArcane(c.Image) {
				if pass != "self" {
					continue
				}
				e.warn("Updating Arcane itself (%s) — the connection may drop; check the UI afterwards.", c.Image)
			} else if pass != string(c.Kind) {
				continue
			}
			if _, ok := e.projects[c.AgentID]; !ok {
				e.projects[c.AgentID], _ = e.C.Projects(ctx, c.AgentID)
			}
			switch c.Kind {
			case Regular:
				e.applyRegular(ctx, c)
			case Patched:
				e.applyPatched(ctx, c)
			}
		}
		if pass != "regular" { // regular + patched changes to a project share one deploy
			e.flushDeploys(ctx)
		}
	}
}

// Skip records candidates the user chose not to update.
func (e *Engine) Skip(c Candidate, why string) { e.record(Skip, c.AgentName, c.Image, why) }

func (e *Engine) projectName(eid, pid string) string {
	for _, p := range e.projects[eid] {
		if p.ID == pid {
			return p.Name
		}
	}
	return pid
}

func projectsOf(conts []ContRef) []string {
	var out []string
	seen := map[string]bool{}
	for _, c := range conts {
		if c.ProjectID != "" && !seen[c.ProjectID] {
			seen[c.ProjectID] = true
			out = append(out, c.ProjectID)
		}
	}
	return out
}

func contsIn(conts []ContRef, pid string) []ContRef {
	var out []ContRef
	for _, c := range conts {
		if c.ProjectID == pid {
			out = append(out, c)
		}
	}
	return out
}

func names(conts []ContRef) string {
	var n []string
	for _, c := range conts {
		n = append(n, c.Name)
	}
	return strings.Join(n, " ")
}

// strip " (will …)" hints from a discovery label
func resultInfo(info string) string {
	if i := strings.Index(info, " (will "); i >= 0 {
		return info[:i]
	}
	return info
}

// upgrade updates conts the normal way (Arcane's updater pulls + recreates). Compose
// services are updated through one of their containers, which recreates every replica.
func (e *Engine) upgrade(ctx context.Context, c Candidate, conts []ContRef) (int, []string) {
	okN := 0
	var errs []string
	type svcs struct {
		ids  []string
		seen map[string]bool
	}
	byProject := map[string]*svcs{}
	var order []string
	for _, ct := range conts {
		if ct.ProjectID != "" && ct.Service != "" {
			s := byProject[ct.ProjectID]
			if s == nil {
				s = &svcs{seen: map[string]bool{}}
				byProject[ct.ProjectID] = s
				order = append(order, ct.ProjectID)
			}
			if !s.seen[ct.Service] {
				s.seen[ct.Service] = true
				s.ids = append(s.ids, ct.ID)
			}
			continue
		}
		var res arcane.UpdaterResult
		err := e.UI.Step(ctx, fmt.Sprintf("[%s] updating %s → %s…", c.AgentName, ct.Name, c.Image), func(ctx context.Context) (err error) {
			res, err = e.C.UpdateContainer(ctx, c.AgentID, ct.ID)
			return err
		})
		if msg := updaterErr(res, err); msg != "" {
			errs = append(errs, ct.Name+": "+msg)
		} else {
			okN++
		}
	}
	for _, pid := range order {
		p := e.projectName(c.AgentID, pid)
		var res arcane.UpdaterResult
		err := e.UI.Step(ctx, fmt.Sprintf("[%s] upgrading %s…", c.AgentName, p), func(ctx context.Context) (err error) {
			res, err = e.C.RunUpdater(ctx, c.AgentID, arcane.UpdaterOptions{Type: "container", ResourceIDs: byProject[pid].ids})
			return err
		})
		if msg := updaterErr(res, err); msg != "" {
			errs = append(errs, p+": "+msg)
		} else {
			okN++
		}
	}
	return okN, errs
}

// updaterErr explains a failed updater run ("" = it worked).
func updaterErr(res arcane.UpdaterResult, err error) string {
	if err != nil {
		return errText(err, 200)
	}
	var msgs []string
	for _, it := range res.Items {
		if it.Error != "" || strings.EqualFold(it.Status, "failed") {
			msgs = append(msgs, cmpOr(it.ResourceName, it.ResourceID)+": "+cmpOr(it.Error, it.Status))
		}
	}
	if len(msgs) == 0 && res.Failed > 0 {
		msgs = append(msgs, fmt.Sprintf("updater failed for %d resources", res.Failed))
	}
	return cut(strings.Join(msgs, "; "), 200)
}

func (e *Engine) upgradeAndRecord(ctx context.Context, c Candidate, conts []ContRef, note string, okSt Status) {
	n, errs := e.upgrade(ctx, c, conts)
	if len(errs) > 0 {
		d := strings.Join(errs, ";")
		if note != "" {
			d += " (" + note + ")"
		}
		e.record(Fail, c.AgentName, c.Image, d)
		return
	}
	d := fmt.Sprintf("updated (%s) — %d project/container(s)", resultInfo(c.Info), n)
	if note != "" {
		d += "; " + note
	}
	e.record(okSt, c.AgentName, c.Image, d)
}

// pullPolicyError: a service's pull_policy makes compose pull its image on every deploy,
// which can't work for a -patched tag that only exists on the agent.
type pullPolicyError struct {
	service, policy, ref string
	already              bool // compose already names ref (an earlier run switched it)
}

func (p *pullPolicyError) Error() string {
	return fmt.Sprintf("service %s has pull_policy: %s, so every deploy pulls %s from its registry, where it doesn't exist (it's only on the agent); remove the pull_policy line or set it to missing",
		p.service, p.policy, p.ref)
}

// pullBlocked reports whether compose content would pull the local-only ref on deploy.
func pullBlocked(cc, ref string, already bool) error {
	if svc, pol := compose.PullingService(cc, ref); svc != "" {
		return &pullPolicyError{service: svc, policy: pol, ref: ref, already: already}
	}
	return nil
}

// retarget switches a project's compose image: lines from from to target (same
// repository, another tag). already is true when the file names only target: an earlier
// run switched it but the containers weren't recreated. Switching to a -patched tag is
// refused (a *pullPolicyError) when the service's pull_policy would pull it on every
// deploy.
func (e *Engine) retarget(ctx context.Context, eid, pid, from, target string) (already bool, err error) {
	cc, err := e.C.ComposeContent(ctx, eid, pid)
	if cc == "" {
		if err != nil {
			return false, fmt.Errorf("couldn't read compose file: %s", errText(err, 120))
		}
		return false, fmt.Errorf("couldn't read compose file")
	}
	local := imageref.IsPatched(target, e.Opt.Suffix)
	out, n := compose.Move(cc, from, imageref.Tag(target))
	if n == 0 {
		if target != "" && compose.Has(cc, target) {
			if local {
				if err := pullBlocked(cc, target, true); err != nil {
					return true, err
				}
			}
			return true, nil
		}
		return false, fmt.Errorf("'%s' not in the main compose file; its image: lines are: %s", from, cut(strings.Join(compose.ImageLines(cc), ","), 200))
	}
	if local {
		if err := pullBlocked(cc, from, false); err != nil {
			return false, err
		}
	}
	if out == cc {
		return false, nil
	}
	if err := e.UI.Step(ctx, "saving compose file…", func(ctx context.Context) error {
		return e.C.SetComposeContent(ctx, eid, pid, out)
	}); err != nil {
		return false, fmt.Errorf("compose update failed: %s", errText(err, 160))
	}
	return false, nil
}

// switchProjects points every project in conts from img at its -patched / plain upstream
// tag and queues a deploy. Returns the containers of projects that couldn't be switched.
func (e *Engine) switchProjects(ctx context.Context, c Candidate, img string, mode compose.Mode, conts []ContRef, label string, okSt Status) []ContRef {
	if mode == compose.Patch {
		return e.moveProjects(ctx, c, img, imageref.Patched(img, e.Opt.Suffix), string(mode), "-"+e.Opt.Suffix, conts, label, okSt)
	}
	return e.moveProjects(ctx, c, img, imageref.Upstream(img, e.Opt.Suffix), string(mode), "upstream", conts, label, okSt)
}

// moveProjects points every project in conts from img at target and queues a deploy
// (no pull: target is local by now). how names the move in messages ("patch",
// "new tag"…) and to the target in the result ("-patched", "18.30"…). Returns the
// containers of projects that couldn't be switched.
func (e *Engine) moveProjects(ctx context.Context, c Candidate, img, target, how, to string, conts []ContRef, label string, okSt Status) []ContRef {
	mode := how
	want := e.imageID(ctx, c.AgentID, target)
	var failed []ContRef
	for _, pid := range projectsOf(conts) {
		p := e.projectName(c.AgentID, pid)
		already, err := e.retarget(ctx, c.AgentID, pid, img, target)
		if pe := (*pullPolicyError)(nil); errors.As(err, &pe) && pe.already {
			// Arcane's updater would pull the -patched tag too, so don't fall back to it
			e.record(Fail, c.AgentName, img, fmt.Sprintf("%s: compose already uses %s, but it can't be deployed: %s", p, target, err))
			continue
		}
		if err != nil {
			e.record(Warn, c.AgentName, p, fmt.Sprintf("%s: couldn't switch compose (%s): %s", img, mode, err))
			failed = append(failed, contsIn(conts, pid)...)
			continue
		}
		how := "compose → " + to
		if already {
			how = "compose already → " + to
			e.info("[%s] %s: compose file already uses %s; recreating its containers", c.AgentName, p, target)
		}
		e.queueDeploy(c.AgentID, pid, "up", deployItem{
			agentName: c.AgentName, project: p, image: img, want: want, conts: contsIn(conts, pid),
			okStatus: okSt, okDetail: fmt.Sprintf("%s; %s, deployed %s", label, how, p),
			failPrefix: fmt.Sprintf("%s: compose switched (%s), but ", p, mode),
		})
	}
	return failed
}

// redeployProjects queues a redeploy of every project in conts (img = the -patched ref
// the containers should run).
func (e *Engine) redeployProjects(ctx context.Context, c Candidate, conts []ContRef, label string) {
	want := e.imageID(ctx, c.AgentID, c.Image)
	for _, pid := range projectsOf(conts) {
		p := e.projectName(c.AgentID, pid)
		if cc, _ := e.C.ComposeContent(ctx, c.AgentID, pid); cc != "" {
			if err := pullBlocked(cc, c.Image, true); err != nil {
				e.record(Fail, c.AgentName, c.Image, fmt.Sprintf("%s; %s not redeployed: %s", label, p, err))
				continue
			}
		}
		e.queueDeploy(c.AgentID, pid, "redeploy", deployItem{
			agentName: c.AgentName, project: p, image: c.Image, want: want, conts: contsIn(conts, pid),
			okStatus: OK, okDetail: fmt.Sprintf("%s; redeployed %s", label, p),
			failPrefix: fmt.Sprintf("%s; redeploy of %s failed: ", label, p),
		})
	}
	if sa := contsIn(conts, ""); len(sa) > 0 {
		e.record(Warn, c.AgentName, c.Image, "standalone container(s) not redeployed, do by hand: "+names(sa))
	}
}

func (e *Engine) pull(ctx context.Context, en, eid, ref string) error {
	return e.UI.Step(ctx, fmt.Sprintf("[%s] pulling %s…", en, ref), func(ctx context.Context) error {
		return e.C.Pull(ctx, eid, ref)
	})
}

func (e *Engine) applyRegular(ctx context.Context, c Candidate) {
	eid, en, img := c.AgentID, c.AgentName, c.Image
	inf := resultInfo(c.Info)
	// src is the image to run: img's new digest, or for a service following version
	// tags the newer tag (Arcane's updater would rewrite the compose tag itself).
	src := img
	if c.NewTag != "" {
		src = imageref.WithTag(img, c.NewTag)
	}
	pref := imageref.Patched(src, e.Opt.Suffix)
	// Only compose services can be pointed at a -patched tag; everything else updates as before.
	if !e.Opt.AutoPatch || !e.patchAPI || pref == "" || len(projectsOf(c.Containers)) == 0 || IsArcane(img) {
		e.upgradeAndRecord(ctx, c, c.Containers, "", OK)
		return
	}
	// unpatched: the same tag goes through Arcane's updater; a new tag is a compose
	// switch (pulled already), with Arcane's updater for what can't be switched
	unpatched := func(note string, st Status) {
		if c.NewTag == "" {
			e.upgradeAndRecord(ctx, c, c.Containers, note, st)
			return
		}
		e.moveRest(ctx, c, src, "new tag", fmt.Sprintf("updated (%s), %s", inf, note), st)
	}

	pre := e.imageID(ctx, eid, src)
	if err := e.pull(ctx, en, eid, src); err != nil {
		e.upgradeAndRecord(ctx, c, c.Containers, "pull for vuln scan failed, not scanned", Warn)
		return
	}
	nw := e.imageID(ctx, eid, src)
	if nw == "" {
		e.upgradeAndRecord(ctx, c, c.Containers, "pulled, but can't find the image in Arcane, not scanned", Warn)
		return
	}
	if nw == pre {
		e.info("[%s] %s: pull didn't change the local image; scanning it anyway", en, src)
	}

	fx := e.scanFixable(ctx, eid, en, src, nw)
	if fx == 0 {
		unpatched("scan: no fixable OS vulns"+e.sevNote(), OK)
		return
	}
	pr := e.runPatch(ctx, eid, en, src, nw, pref)
	if pr.err != "" {
		unpatched(fmt.Sprintf("%s but patch failed: %s — running UNPATCHED", fxNote(fx), cut(pr.err, 160)), Warn)
		return
	}
	if pr.rec.PackagesUpdated != nil && *pr.rec.PackagesUpdated == 0 {
		unpatched("Copacetic found nothing to update, kept unpatched", OK)
		return
	}

	// patched: point compose projects at the -patched tag; standalone + unswitchable → plain update
	label := fmt.Sprintf("updated (%s), patched %s", inf, fxNote(fx))
	if n := pr.pkgsNote(); n != "" {
		label += " (" + n + ")"
	}
	to := "-" + e.Opt.Suffix
	if c.NewTag != "" {
		to = imageref.Tag(pref)
	}
	rest := e.moveProjects(ctx, c, img, pref, string(compose.Patch), to, c.Containers, label, OK)
	rest = append(rest, contsIn(c.Containers, "")...)
	if len(rest) > 0 {
		e.upgradeAndRecord(ctx, c, rest, "these run UNPATCHED (standalone or compose not switchable)", Warn)
	}
}

// moveRest switches c's compose projects to target and hands whatever can't be switched
// (standalone containers, unswitchable projects) to Arcane's updater.
func (e *Engine) moveRest(ctx context.Context, c Candidate, target, how, label string, st Status) {
	rest := e.moveProjects(ctx, c, c.Image, target, how, imageref.Tag(target), c.Containers, label, st)
	rest = append(rest, contsIn(c.Containers, "")...)
	if len(rest) > 0 {
		e.upgradeAndRecord(ctx, c, rest, "these weren't switched by arcane-update (standalone or compose not switchable)", Warn)
	}
}

func (e *Engine) applyPatched(ctx context.Context, c Candidate) {
	eid, en, img, up := c.AgentID, c.AgentName, c.Image, c.Upstream
	inf := resultInfo(c.Info)
	conts := c.Containers
	sfx := "-" + e.Opt.Suffix
	// plain is the unpatched image to fall back to and pref the -patched one to build:
	// img's own tags, or the newer version tag's when the service follows tags
	plain, pref := imageref.Upstream(img, e.Opt.Suffix), img
	if c.NewTag != "" {
		plain, pref = up, imageref.Patched(up, e.Opt.Suffix)
	}
	toPlain := func(label string, st Status) []ContRef {
		if c.NewTag == "" {
			return e.switchProjects(ctx, c, img, compose.Unpatch, conts, label, st)
		}
		return e.moveProjects(ctx, c, img, plain, "new tag", imageref.Tag(plain), conts, label, st)
	}
	if !e.patchAPI {
		e.record(Fail, en, img, "upstream has an update, but the patch API wasn't found — patch by hand")
		return
	}
	preUp := e.imageID(ctx, eid, up)
	if err := e.pull(ctx, en, eid, up); err != nil {
		e.record(Fail, en, img, fmt.Sprintf("pull of %s failed: %s", up, errText(err, 160)))
		return
	}
	newUp := e.imageID(ctx, eid, up)
	if newUp == "" {
		e.record(Fail, en, img, fmt.Sprintf("pulled %s but can't find it in Arcane", up))
		return
	}
	// Nothing new pulled (or upstream wasn't local, so we can't tell from the pull):
	// decide from patch history whether -patched already holds this upstream image.
	// (A new tag always gets its own -patched image.)
	if c.NewTag == "" && (newUp == preUp || preUp == "") {
		pf := e.patchedFrom(ctx, eid, img, newUp)
		if pf == "yes" || (pf == "unknown" && preUp != "") {
			cl, _ := e.C.Containers(ctx, eid, false)
			if stale := staleIn(cl, conts, e.imageID(ctx, eid, img)); len(stale) > 0 {
				e.redeployProjects(ctx, c, conts, fmt.Sprintf("%s image was built but not running (%s)", sfx, strings.Join(stale, " ")))
			} else {
				e.record(Skip, en, img, fmt.Sprintf("pulled %s: no new upstream image", up))
			}
			return
		}
		if pf == "no" {
			e.info("[%s] %s was built from an older %s; re-patching", en, sfx, up)
		}
	}

	fx := e.scanFixable(ctx, eid, en, up, newUp)
	if e.Opt.AutoPatch && fx == 0 && len(projectsOf(conts)) > 0 {
		// nothing left to patch: run the plain upstream image (next run treats it as regular again)
		failed := toPlain(fmt.Sprintf("new upstream (%s) has no fixable OS vulns%s, patch not needed", inf, e.sevNote()), OK)
		sa := contsIn(conts, "")
		if len(failed) == 0 {
			if len(sa) > 0 {
				e.record(Warn, en, img, "standalone container(s) not touched, do by hand: "+names(sa))
			}
			return
		}
		e.info("[%s] couldn't switch every project back to %s; patching for the rest", en, up)
		conts = failed
	}

	pr := e.runPatch(ctx, eid, en, up, newUp, pref)
	if pr.err == "" {
		label := "patched new upstream (" + inf
		if n := pr.pkgsNote(); n != "" {
			label += "; " + n
		}
		label += ")"
		if c.NewTag == "" {
			e.redeployProjects(ctx, c, conts, label)
			return
		}
		e.moveProjects(ctx, c, img, pref, "new tag", imageref.Tag(pref), conts, label, OK)
		if sa := contsIn(conts, ""); len(sa) > 0 {
			e.record(Warn, en, img, fmt.Sprintf("standalone container(s) not switched to %s, do by hand: %s", pref, names(sa)))
		}
		return
	}

	e.record(Fail, en, img, "patch failed: "+cut(pr.err, 200))
	if e.Opt.Fallback == FallbackNever {
		return
	}
	var ps []string
	for _, pid := range projectsOf(conts) {
		ps = append(ps, e.projectName(eid, pid))
	}
	if len(ps) == 0 {
		return
	}
	if e.Opt.Fallback == FallbackAlways ||
		e.UI.Confirm(ctx, fmt.Sprintf("Patch of %s failed. Switch [%s] on %s to unpatched %s and redeploy?", up, strings.Join(ps, ","), en, plain)) {
		toPlain("patch failed → now running UNPATCHED "+plain, Warn)
	} else {
		e.record(Skip, en, img, "left on old patched image (you declined fallback)")
	}
}
