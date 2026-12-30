package engine

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"

	"src.erdely.in/mike/arcane-update/internal/arcane"
)

const (
	absRef = "docker.io/advplyr/audiobookshelf:latest"
	barRef = "ghcr.io/foo/bar:1.0-patched"
	barUp  = "ghcr.io/foo/bar:1.0"
)

// standard: a regular image with an update (audiobookshelf, project abs) and a
// -patched image whose upstream has a new image (bar, project bar). With sameProject
// both services live in project abs.
func standard(t *testing.T, sameProject bool) *fake {
	f := newFake(t)
	f.image(absRef, "sha256:old1")
	f.upstream(absRef, "sha256:new1")
	f.image(barUp, "sha256:old2")
	f.upstream(barUp, "sha256:new2")
	f.image(barRef, "sha256:oldp2")
	f.patches = []arcane.PatchRecord{{ID: "x", OriginalRef: barUp, OriginalImageID: "sha256:old2", PatchedRef: barRef, Status: "completed"}}
	f.container("audiobookshelf", absRef, "abs", "audiobookshelf", &arcane.UpdateInfo{HasUpdate: true, CurrentVersion: "2.1", LatestVersion: "2.2"})
	if sameProject {
		f.container("bar", barRef, "abs", "bar", nil)
		f.project("p1", "abs", "services:\n  audiobookshelf:\n    image: "+absRef+"\n  bar:\n    image: \""+barRef+"\"   # keep me\n")
	} else {
		f.container("bar", barRef, "bar", "bar", nil)
		f.project("p1", "abs", "services:\n  audiobookshelf:\n    image: "+absRef+"\n")
		f.project("p2", "bar", "services:\n  bar:\n    image: \""+barRef+"\"   # keep me\n")
	}
	return f
}

func opts() Options { o := DefaultOptions(); o.Fallback = FallbackAlways; return o }

type tally map[Status]int

func count(res []Result) tally {
	n := tally{}
	for _, r := range res {
		n[r.Status]++
	}
	return n
}

func find(t *testing.T, res []Result, st Status, target, contains string) Result {
	t.Helper()
	for _, r := range res {
		if r.Status == st && r.Target == target && strings.Contains(r.Detail, contains) {
			return r
		}
	}
	t.Fatalf("no %s result for %s containing %q in:\n%s", st, target, contains, dump(res))
	return Result{}
}

func dump(res []Result) string {
	var b strings.Builder
	for _, r := range res {
		b.WriteString(string(r.Status) + "\t" + r.Target + "\t" + r.Detail + "\n")
	}
	return b.String()
}

func TestPatchAndRedeploy(t *testing.T) {
	f := standard(t, false)
	e, cands := f.run(opts())
	if len(cands) != 2 {
		t.Fatalf("want 2 candidates, got %+v", cands)
	}
	res := e.Results()
	if n := count(res); n[OK] != 2 || n[Fail]+n[Warn] != 0 {
		t.Fatalf("unexpected results:\n%s", dump(res))
	}
	find(t, res, OK, absRef, "updated (2.1 → 2.2), patched 1 fixable vuln(s) (4 package(s) updated); compose → -patched, deployed abs")
	find(t, res, OK, barRef, "patched new upstream (upstream new digest ; 4 package(s) updated); redeployed bar")

	if got := f.compose("p1"); !strings.Contains(got, "image: "+absRef+"-patched\n") {
		t.Errorf("compose p1 not switched:\n%s", got)
	}
	if got := f.compose("p2"); !strings.Contains(got, `image: "`+barRef+`"   # keep me`) {
		t.Errorf("compose p2 changed:\n%s", got)
	}
	if c := f.cont("audiobookshelf"); c.Image != absRef+"-patched" || c.ImageID != f.images["advplyr/audiobookshelf:latest-patched"] {
		t.Errorf("audiobookshelf not on the patched image: %+v", c)
	}
	if c := f.cont("bar"); c.ImageID != f.images["ghcr.io/foo/bar:1.0-patched"] || c.ImageID == "sha256:oldp2" {
		t.Errorf("bar not on the new patched image: %+v", c)
	}
	if want := []string{"p1:up", "p2:redeploy"}; !slices.Equal(f.deploys, want) {
		t.Errorf("deploys = %v, want %v", f.deploys, want)
	}
}

func TestOneDeployPerProject(t *testing.T) {
	f := standard(t, true)
	e, _ := f.run(opts())
	res := e.Results()
	if n := count(res); n[OK] != 2 || n[Fail]+n[Warn] != 0 {
		t.Fatalf("unexpected results:\n%s", dump(res))
	}
	if want := []string{"p1:redeploy"}; !slices.Equal(f.deploys, want) {
		t.Errorf("deploys = %v, want %v (one per project)", f.deploys, want)
	}
	for _, n := range []string{"audiobookshelf", "bar"} {
		if c := f.cont(n); !strings.HasPrefix(c.ImageID, "sha256:patched") {
			t.Errorf("%s not on a patched image: %+v", n, c)
		}
	}
}

func TestDeployErrorButUpdated(t *testing.T) {
	f := standard(t, true)
	f.deployErr = true
	e, _ := f.run(opts())
	res := e.Results()
	if n := count(res); n[OK] != 2 || n[Warn] != 1 || n[Fail] != 0 {
		t.Fatalf("unexpected results:\n%s", dump(res))
	}
	find(t, res, Warn, "abs", "Arcane reported 'failed to deploy project: container media-flaresolverr-route-add-1 exited (0)' on deploy, but the updated containers are running")
}

func TestForceRecreate(t *testing.T) {
	f := standard(t, true)
	f.brokenDeploy = true
	e, _ := f.run(opts())
	res := e.Results()
	if n := count(res); n[OK] != 2 || n[Fail] != 0 {
		t.Fatalf("unexpected results:\n%s", dump(res))
	}
	if !slices.Contains(f.deploys, "p1:up:force") {
		t.Errorf("no force-recreate: %v", f.deploys)
	}
}

func TestForceRecreateBroken(t *testing.T) {
	f := standard(t, true)
	f.brokenDeploy, f.forceBroken = true, true
	e, _ := f.run(opts())
	res := e.Results()
	if n := count(res); n[Fail] != 2 {
		t.Fatalf("unexpected results:\n%s", dump(res))
	}
	find(t, res, Fail, absRef, "abs: compose switched (patch), but still running the old image: audiobookshelf")
	find(t, res, Fail, barRef, "redeploy of abs failed: still running the old image: bar")
}

func TestPatchFailsFallback(t *testing.T) {
	f := standard(t, true)
	f.failPatch = true
	e, _ := f.run(opts())
	res := e.Results()
	find(t, res, Warn, absRef, "1 fixable vuln(s) but patch failed: copa exploded — running UNPATCHED")
	find(t, res, Fail, barRef, "patch failed: copa exploded")
	find(t, res, Warn, barRef, "patch failed → now running UNPATCHED "+barUp+"; compose → upstream, deployed abs")
	if c := f.cont("bar"); c.Image != barUp || c.ImageID != "sha256:new2" {
		t.Errorf("bar not on upstream: %+v", c)
	}
	if c := f.cont("audiobookshelf"); c.ImageID != "sha256:new1" {
		t.Errorf("audiobookshelf not updated: %+v", c)
	}
}

func TestPatchFailsNoFallback(t *testing.T) {
	f := standard(t, false)
	f.failPatch = true
	o := opts()
	o.Fallback = FallbackNever
	e, _ := f.run(o)
	res := e.Results()
	find(t, res, Fail, barRef, "patch failed")
	if strings.Contains(f.compose("p2"), barUp+"\"") {
		t.Errorf("compose rewritten despite FallbackNever")
	}
}

func TestNoFixableUnpatches(t *testing.T) {
	f := standard(t, false)
	f.vulns["sha256:new2"] = nil
	f.vulns["sha256:new1"] = nil
	e, _ := f.run(opts())
	res := e.Results()
	find(t, res, OK, barRef, "has no fixable OS vulns, patch not needed; compose → upstream, deployed bar")
	find(t, res, OK, absRef, "scan: no fixable OS vulns")
	if got := f.compose("p2"); !strings.Contains(got, `image: "`+barUp+`"   # keep me`) {
		t.Errorf("compose p2 not switched back:\n%s", got)
	}
	if c := f.cont("bar"); c.ImageID != "sha256:new2" {
		t.Errorf("bar not on new upstream: %+v", c)
	}
}

func TestComposeMismatch(t *testing.T) {
	f := standard(t, false)
	f.projects[0].Compose = "services:\n  audiobookshelf:\n    image: ${ABS_IMAGE}\n  db:\n    image: postgres:16\n"
	e, _ := f.run(opts())
	res := e.Results()
	find(t, res, Warn, "abs", "couldn't switch compose (patch): '"+absRef+"' not in the main compose file; its image: lines are: ${ABS_IMAGE},postgres:16")
	find(t, res, Warn, absRef, "these run UNPATCHED")
	if c := f.cont("audiobookshelf"); c.ImageID != "sha256:new1" {
		t.Errorf("audiobookshelf not updated: %+v", c)
	}
}

func TestUpdaterError(t *testing.T) {
	f := standard(t, false)
	f.updaterFail = true
	o := opts()
	o.AutoPatch = false
	e, _ := f.run(o)
	find(t, e.Results(), Fail, absRef, "abs: audiobookshelf: no update available for "+absRef)
}

// The user's bazarr case: upstream not pulled locally, so Arcane says "no update"; the
// registry digest differs from what -patched was built from → pull, patch, redeploy.
func TestPatchedUpstreamNotLocal(t *testing.T) {
	f := standard(t, false)
	delete(f.images, "ghcr.io/foo/bar:1.0")
	f.digests["ghcr.io/foo/bar:1.0"] = "sha256:d1g3st"
	f.patches[0].OriginalDigest = barUp + "@sha256:olddigest"
	e, cands := f.run(opts())
	var bar Candidate
	for _, c := range cands {
		if c.Image == barRef {
			bar = c
		}
	}
	if !strings.Contains(bar.Info, "upstream has a new image (d1g3st) since -patched was built") {
		t.Fatalf("bar candidate: %+v", bar)
	}
	find(t, e.Results(), OK, barRef, "redeployed bar")
}

func TestPatchedUpstreamNotLocalCurrent(t *testing.T) {
	f := standard(t, false)
	delete(f.images, "ghcr.io/foo/bar:1.0")
	f.digests["ghcr.io/foo/bar:1.0"] = "sha256:same"
	f.patches[0].OriginalDigest = barUp + "@sha256:same"
	e, cands := f.run(opts())
	if len(cands) != 1 {
		t.Fatalf("want only audiobookshelf, got %+v", cands)
	}
	find(t, e.Results(), Skip, barRef, "patched; upstream already current")
}

// A -patched image that was rebuilt but never reached its container.
func TestStalePatchedRedeploy(t *testing.T) {
	f := standard(t, false)
	f.registry["ghcr.io/foo/bar:1.0"] = "sha256:old2" // upstream current
	f.image(barRef, "sha256:newp2")                   // tag moved; container still on oldp2
	f.patches[0].PatchedImageID = "sha256:newp2"
	e, cands := f.run(opts())
	var bar Candidate
	for _, c := range cands {
		if c.Image == barRef {
			bar = c
		}
	}
	if !strings.Contains(bar.Info, "-patched image is newer than what's running in: bar") {
		t.Fatalf("bar candidate: %+v", bar)
	}
	find(t, e.Results(), OK, barRef, "-patched image was built but not running (bar); redeployed bar")
	if c := f.cont("bar"); c.ImageID != "sha256:newp2" {
		t.Errorf("bar not redeployed: %+v", c)
	}
}

// Docker lists a container by image ID once its tag moved on; discovery must recover the ref.
func TestImageIDListedContainer(t *testing.T) {
	f := standard(t, false)
	f.registry["ghcr.io/foo/bar:1.0"] = "sha256:old2"
	f.created[f.conts[1].ID] = f.conts[1].Image
	f.conts[1].Image = "sha256:" + strings.Repeat("a", 64)
	f.image(barRef, "sha256:newp2")
	e, cands := f.run(opts())
	found := false
	for _, c := range cands {
		if c.Image == barRef && c.Kind == Patched {
			found = true
		}
	}
	if !found {
		t.Fatalf("container listed by image ID not resolved: %+v", cands)
	}
	find(t, e.Results(), OK, barRef, "redeployed bar")
}

func TestNoAutoPatch(t *testing.T) {
	f := standard(t, false)
	o := opts()
	o.AutoPatch = false
	e, _ := f.run(o)
	find(t, e.Results(), OK, absRef, "updated (2.1 → 2.2) — 1 project/container(s)")
	if strings.Contains(f.compose("p1"), "-patched") {
		t.Error("compose switched with AutoPatch off")
	}
}

func TestCancelledRunReportsQueuedDeploys(t *testing.T) {
	f := standard(t, false)
	e := New(nil, opts(), &testUI{})
	e.queue.add("j1", "p1", "up", deployItem{agentName: "jupiter", project: "abs", image: absRef,
		failPrefix: "abs: compose switched (patch), but "})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	e.flushDeploys(ctx)
	find(t, e.Results(), Warn, absRef, "abs: compose switched (patch), but not deployed: run cancelled (deploy abs by hand)")
	if len(f.deploys) != 0 {
		t.Errorf("deployed after cancel: %v", f.deploys)
	}
}

// Discovery reads each agent's image list once and matches references locally
// (Arcane's search doesn't match full references).
func TestDiscoverListsImagesOnce(t *testing.T) {
	f := standard(t, false)
	c := arcane.New("http://arcane.test", "k")
	c.HTTP = &http.Client{Transport: handlerTransport{f}}
	e := New(c, opts(), &testUI{})
	ctx := context.Background()
	agents, err := e.AgentList(ctx)
	if err != nil {
		t.Fatal(err)
	}
	cands := e.Discover(ctx, agents)
	if len(cands) != 2 {
		t.Fatalf("got %d candidates, want 2: %+v", len(cands), cands)
	}
	n := 0
	for _, call := range f.calls {
		if strings.HasSuffix(call, "/images") {
			n++
		}
	}
	if n != 1 {
		t.Errorf("image list fetched %d times during discovery, want 1: %v", n, f.calls)
	}
	if len(e.imgSnap) != 0 {
		t.Error("image snapshot kept after discovery")
	}
}

// The user's logseq case: an earlier run switched compose to -patched but the
// container was never recreated, so it still runs the plain tag and keeps showing up
// as a regular update. The compose file needs no edit; just deploy it.
func TestComposeAlreadyPatched(t *testing.T) {
	f := standard(t, false)
	const want = "services:\n  audiobookshelf:\n    image: " + absRef + "-patched\n"
	f.projects[0].Compose = want
	e, _ := f.run(opts())
	res := e.Results()
	find(t, res, OK, absRef, "compose already → -patched, deployed abs")
	for _, r := range res {
		if r.Status == Warn || r.Status == Fail {
			t.Errorf("unexpected %s: %s %s", r.Status, r.Target, r.Detail)
		}
	}
	if got := f.compose("p1"); got != want {
		t.Errorf("compose changed:\n%s", got)
	}
	if c := f.cont("audiobookshelf"); !strings.HasPrefix(c.ImageID, "sha256:patched") {
		t.Errorf("audiobookshelf not on the patched image: %+v", c)
	}
}

// pull_policy: always (or a refresh window) makes compose pull on every deploy, which
// fails for a -patched tag that only exists on the agent: don't switch to it.
func TestPullPolicyBlocksPatch(t *testing.T) {
	f := standard(t, false)
	const cc = "services:\n  audiobookshelf:\n    image: " + absRef + "\n    pull_policy: always\n"
	f.projects[0].Compose = cc
	e, _ := f.run(opts())
	res := e.Results()
	find(t, res, Warn, "abs", "couldn't switch compose (patch): service audiobookshelf has pull_policy: always, so every deploy pulls "+absRef+" from its registry")
	find(t, res, Warn, absRef, "these run UNPATCHED")
	if got := f.compose("p1"); got != cc {
		t.Errorf("compose changed:\n%s", got)
	}
	if c := f.cont("audiobookshelf"); c.ImageID != "sha256:new1" {
		t.Errorf("audiobookshelf not updated: %+v", c)
	}
}

// Already switched (the user's logseq case) with pull_policy: always: deploying fails
// and so would Arcane's updater, so say what to change instead of trying either.
func TestPullPolicyBlocksAlreadyPatched(t *testing.T) {
	f := standard(t, false)
	const cc = "services:\n  audiobookshelf:\n    pull_policy: daily\n    image: " + absRef + "-patched\n"
	f.projects[0].Compose = cc
	e, _ := f.run(opts())
	res := e.Results()
	find(t, res, Fail, absRef, "abs: compose already uses "+absRef+"-patched, but it can't be deployed: service audiobookshelf has pull_policy: daily")
	for _, r := range res {
		if r.Target == absRef && r.Status != Fail {
			t.Errorf("unexpected %s: %s", r.Status, r.Detail)
		}
	}
	if got := f.compose("p1"); got != cc {
		t.Errorf("compose changed:\n%s", got)
	}
	for _, d := range f.deploys {
		if strings.HasPrefix(d, "p1:") {
			t.Errorf("abs deployed: %v", f.deploys)
		}
	}
	if c := f.cont("audiobookshelf"); c.ImageID != "sha256:old1" {
		t.Errorf("abs touched: %+v", c)
	}
}

func TestPullPolicyBlocksRedeploy(t *testing.T) {
	f := standard(t, false)
	f.projects[1].Compose = "services:\n  bar:\n    image: \"" + barRef + "\"\n    pull_policy: always\n"
	e, _ := f.run(opts())
	find(t, e.Results(), Fail, barRef, "bar not redeployed: service bar has pull_policy: always")
}

const (
	atuin   = "ghcr.io/atuinsh/atuin"
	atuin29 = atuin + ":18.29"
	atuin30 = atuin + ":18.30"
)

// A compose service following version tags (updater.strategy: tag): Arcane reports
// the newer tag. arcane-update pulls, scans and patches the new tag, and moves compose
// to its -patched tag.
func tagFake(t *testing.T) *fake {
	f := newFake(t)
	f.image(atuin29, "sha256:a29")
	f.upstream(atuin30, "sha256:a30")
	f.container("atuin", atuin29, "atuin", "atuin", &arcane.UpdateInfo{HasUpdate: true, UpdateType: "tag", CurrentVersion: "18.29", LatestVersion: "18.30"})
	f.conts[0].Labels["com.getarcaneapp.arcane.updater.strategy"] = "tag"
	f.project("p1", "atuin", "services:\n  atuin:\n    image: "+atuin29+"   # pinned\n")
	return f
}

func TestTagUpdatePatched(t *testing.T) {
	f := tagFake(t)
	e, cands := f.run(opts())
	if len(cands) != 1 || cands[0].NewTag != "18.30" || cands[0].Info != "18.29 → 18.30 (new tag)" {
		t.Fatalf("candidates: %+v", cands)
	}
	find(t, e.Results(), OK, atuin29, "updated (18.29 → 18.30 (new tag)), patched 1 fixable vuln(s) (4 package(s) updated); compose → 18.30-patched, deployed atuin")
	if got := f.compose("p1"); got != "services:\n  atuin:\n    image: "+atuin30+"-patched   # pinned\n" {
		t.Errorf("compose:\n%s", got)
	}
	if c := f.cont("atuin"); c.ImageID != "sha256:patched1-of-sha256:a30" {
		t.Errorf("atuin runs %+v", c)
	}
	if !slices.Contains(f.calls, "POST /api/agents/j1/images/pull") || len(f.listed) != 0 {
		t.Errorf("calls %v, listed %v", f.calls, f.listed)
	}
}

func TestTagUpdateNothingToPatch(t *testing.T) {
	f := tagFake(t)
	f.vulns["sha256:a30"] = []arcane.Vulnerability{}
	e, _ := f.run(opts())
	find(t, e.Results(), OK, atuin29, "updated (18.29 → 18.30 (new tag)), scan: no fixable OS vulns; compose → 18.30, deployed atuin")
	if got := f.compose("p1"); !strings.Contains(got, "image: "+atuin30+"   # pinned") {
		t.Errorf("compose:\n%s", got)
	}
	if c := f.cont("atuin"); c.ImageID != "sha256:a30" {
		t.Errorf("atuin runs %+v", c)
	}
}

// A -patched service following version tags: Arcane only checks the local -patched tag,
// so arcane-update lists the upstream's tags itself and moves to the newest allowed.
func patchedTagFake(t *testing.T) *fake {
	f := newFake(t)
	f.image(atuin29, "sha256:a29")
	f.image(atuin29+"-patched", "sha256:p29")
	f.upstream(atuin30, "sha256:a30")
	f.tags = map[string][]string{atuin: {"18.28", "18.29", "18.30", "19.0", "latest"}}
	f.patches = []arcane.PatchRecord{{ID: "x", OriginalRef: atuin29, OriginalImageID: "sha256:a29", PatchedRef: atuin29 + "-patched", Status: "completed"}}
	f.container("atuin", atuin29+"-patched", "atuin", "atuin", nil)
	f.conts[0].Labels["com.getarcaneapp.arcane.updater.strategy"] = "tag"
	f.project("p1", "atuin", "services:\n  atuin:\n    image: "+atuin29+"-patched\n")
	return f
}

func TestPatchedFollowsTags(t *testing.T) {
	f := patchedTagFake(t)
	e, cands := f.run(opts())
	if len(cands) != 1 || cands[0].Upstream != atuin30 || cands[0].NewTag != "18.30" {
		t.Fatalf("candidates: %+v", cands)
	}
	find(t, e.Results(), OK, atuin29+"-patched", "patched new upstream (upstream 18.29 → 18.30 (new tag); 4 package(s) updated); compose → 18.30-patched, deployed atuin")
	if got := f.compose("p1"); got != "services:\n  atuin:\n    image: "+atuin30+"-patched\n" {
		t.Errorf("compose:\n%s", got)
	}
	if c := f.cont("atuin"); c.ImageID != "sha256:patched1-of-sha256:a30" {
		t.Errorf("atuin runs %+v", c)
	}
	if !slices.Equal(f.listed, []string{atuin}) {
		t.Errorf("listed %v", f.listed)
	}
}

func TestPatchedFollowsTagsPatchFails(t *testing.T) {
	f := patchedTagFake(t)
	f.failPatch = true
	e, _ := f.run(opts()) // fallback always
	res := e.Results()
	find(t, res, Fail, atuin29+"-patched", "patch failed: copa exploded")
	find(t, res, Warn, atuin29+"-patched", "patch failed → now running UNPATCHED "+atuin30+"; compose → 18.30, deployed atuin")
	if c := f.cont("atuin"); c.ImageID != "sha256:a30" {
		t.Errorf("atuin runs %+v", c)
	}
}

func TestPatchedTagListFails(t *testing.T) {
	f := patchedTagFake(t)
	f.tagErr = errors.New("ghcr.io: 503 Service Unavailable")
	_, cands := f.run(opts())
	for _, c := range cands {
		if c.NewTag != "" {
			t.Errorf("candidate with a new tag: %+v", c)
		}
	}
	if !slices.ContainsFunc(f.uiLines(), func(l string) bool {
		return strings.Contains(l, "warn: [jupiter] couldn't list the tags of "+atuin+": ghcr.io: 503 Service Unavailable; checking the current tag only")
	}) {
		t.Errorf("no warning in %q", f.uiLines())
	}
}

func TestPatchedWithoutLabelsListsNoTags(t *testing.T) {
	f := patchedTagFake(t)
	delete(f.conts[0].Labels, "com.getarcaneapp.arcane.updater.strategy")
	f.run(opts())
	if len(f.listed) != 0 {
		t.Errorf("listed %v", f.listed)
	}
}
