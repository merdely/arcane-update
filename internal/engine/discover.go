package engine

import (
	"context"
	"fmt"
	"slices"
	"sort"
	"strings"

	"src.erdely.in/mike/arcane-update/internal/arcane"
	"src.erdely.in/mike/arcane-update/internal/imageref"
	"src.erdely.in/mike/arcane-update/internal/tags"
)

// AgentList returns the enabled agents, filtered by Options.Agents.
func (e *Engine) AgentList(ctx context.Context) ([]arcane.Agent, error) {
	all, err := e.C.Agents(ctx)
	if err != nil {
		return nil, fmt.Errorf("could not list agents: %w", err)
	}
	var out []arcane.Agent
	for _, a := range all {
		if a.Enabled != nil && !*a.Enabled {
			continue
		}
		if len(e.Opt.Agents) > 0 && !slices.Contains(e.Opt.Agents, a.Name) && !slices.Contains(e.Opt.Agents, a.ID) {
			continue
		}
		out = append(out, a)
	}
	return out, nil
}

// Discover finds every candidate on the selected agents. Images that need nothing are
// recorded as skipped.
func (e *Engine) Discover(ctx context.Context, agents []arcane.Agent) []Candidate {
	if len(agents) == 0 {
		return nil
	}
	// Is the patch API there? (needs vulnerability management + Copacetic on the server)
	_, err := e.C.Patches(ctx, agents[0].ID, "", 1)
	e.patchAPI = err == nil
	if err != nil {
		e.warn("couldn't use Arcane's image-patch API (%s) — patched images will be reported, not patched", errText(err, 120))
	}
	var out []Candidate
	for _, a := range agents {
		if ctx.Err() != nil {
			break
		}
		out = append(out, e.discoverAgent(ctx, a)...)
	}
	return out
}

func (e *Engine) discoverAgent(ctx context.Context, a arcane.Agent) []Candidate {
	eid, en := a.ID, a.Name
	if e.Opt.Refresh {
		if err := e.UI.Step(ctx, fmt.Sprintf("[%s] checking registries for updates…", en), func(ctx context.Context) error {
			return e.C.CheckAllUpdates(ctx, eid)
		}); err != nil {
			e.warn("[%s] registry re-check failed, using cached update info", en)
		}
	}
	var cl []arcane.Container
	if err := e.UI.Step(ctx, fmt.Sprintf("[%s] reading containers…", en), func(ctx context.Context) (err error) {
		cl, err = e.C.Containers(ctx, eid, false)
		return err
	}); err != nil {
		e.record(Fail, en, "(agent)", "could not list containers: "+errText(err, 200))
		return nil
	}
	defer e.snapshotImages(ctx, eid)()
	ul, _ := e.C.Containers(ctx, eid, true)
	pl, _ := e.C.Projects(ctx, eid)
	e.projects[eid] = pl

	// Once a pull or patch moves a container's tag to a newer image, Docker lists that
	// container by its old image ID. Recover the ref it was created from, or a patched
	// container looks unpatched and an outdated one shows up as a bare digest.
	fixed := map[string]string{}
	for _, c := range slices.Concat(cl, ul) {
		if _, done := fixed[c.ID]; done || !imageref.IsImageID(c.Image) {
			continue
		}
		ref, err := e.C.ContainerImage(ctx, eid, c.ID)
		if err == nil && ref != "" && !imageref.IsImageID(ref) {
			fixed[c.ID] = ref
		} else {
			fixed[c.ID] = c.Image
		}
	}
	for _, l := range [][]arcane.Container{cl, ul} {
		for i := range l {
			if r, ok := fixed[l[i].ID]; ok {
				l[i].Image = r
			}
		}
	}

	refOf := contRefMaker(pl)
	var out []Candidate

	// regular images with an update (not blocked by cool-down)
	for _, g := range groupByImage(ul, func(c arcane.Container) bool {
		return c.UpdateInfo != nil && c.UpdateInfo.HasUpdate && !c.UpdateInfo.Blocked && !imageref.IsPatched(c.Image, e.Opt.Suffix)
	}) {
		u := *g.conts[0].UpdateInfo
		cd := Candidate{AgentID: eid, AgentName: en, Kind: Regular, Image: g.image,
			Info: updateText(u), Containers: mapSlice(g.conts, refOf)}
		// a service that follows version tags (updater.strategy: tag): Arcane found a newer tag
		if u.UpdateType == "tag" && u.LatestVersion != "" && u.LatestVersion != imageref.Tag(g.image) {
			cd.NewTag = u.LatestVersion
			cd.Info = imageref.Tag(g.image) + " → " + u.LatestVersion + " (new tag)"
		}
		out = append(out, cd)
	}

	// patched images: check their *upstream* ref. Arcane treats -patched tags as local
	// builds, so it never reports them outdated. "Upstream current" isn't enough either: an
	// earlier run may have pulled upstream without the patch or the redeploy landing.
	for _, g := range groupByImage(cl, func(c arcane.Container) bool { return imageref.IsPatched(c.Image, e.Opt.Suffix) }) {
		img := g.image
		up := imageref.Upstream(img, e.Opt.Suffix)
		conts := mapSlice(g.conts, refOf)
		if nt := e.newerTag(ctx, en, up, g.conts[0].Labels); nt != "" {
			out = append(out, Candidate{AgentID: eid, AgentName: en, Kind: Patched, Image: img,
				Upstream: imageref.WithTag(up, nt), NewTag: nt, Containers: conts,
				Info: "upstream " + imageref.Tag(up) + " → " + nt + " (new tag)"})
			continue
		}
		info, skip := e.patchedStatus(ctx, eid, img, up, conts, cl)
		if skip {
			e.record(Skip, en, img, "patched; upstream already current")
			continue
		}
		out = append(out, Candidate{AgentID: eid, AgentName: en, Kind: Patched, Image: img, Upstream: up, Info: info, Containers: conts})
	}
	return out
}

// newerTag is the newer version tag a -patched service's upstream should move to, when
// its labels make it follow version tags ("" otherwise, or when its tag is the newest).
// Arcane can't tell: it only checks the local -patched tag.
func (e *Engine) newerTag(ctx context.Context, en, up string, labels map[string]string) string {
	follows, err := tags.Follows(up, labels)
	if err != nil {
		e.warn("[%s] %s", en, err)
		return ""
	}
	if !follows || e.Tags == nil {
		return ""
	}
	var nt string
	err = e.UI.Step(ctx, fmt.Sprintf("[%s] checking %s for newer tags…", en, imageref.Repo(up)), func(ctx context.Context) (err error) {
		nt, err = tags.Newer(ctx, e.Tags, up, labels)
		return err
	})
	if err != nil {
		e.warn("[%s] %s; checking the current tag only", en, errText(err, 200))
		return ""
	}
	return nt
}

// patchedStatus explains why a -patched image needs work, or says to skip it.
func (e *Engine) patchedStatus(ctx context.Context, eid, img, up string, conts []ContRef, cl []arcane.Container) (string, bool) {
	sfx := "-" + e.Opt.Suffix
	chk, err := e.C.CheckUpdate(ctx, eid, up)
	switch {
	case err != nil || chk.Error != "":
		return "upstream status unknown (will pull to find out)", false
	case chk.HasUpdate:
		return "upstream " + updateText(chk), false
	}
	tag := e.imageID(ctx, eid, img)
	upid := e.imageID(ctx, eid, up)
	row := ""
	// Without a local upstream image (e.g. pruned as unused) Arcane has nothing to
	// compare and says "no update": compare the registry digest with what we patched.
	if upid == "" {
		switch e.patchedFrom(ctx, eid, img, chk.LatestDigest) {
		case "no":
			row = fmt.Sprintf("upstream has a new image (%s) since %s was built (will pull + patch)", shortDigest(chk.LatestDigest), sfx)
		case "unknown":
			row = "upstream not pulled locally and no patch history (will pull to find out)"
		}
	} else if e.patchedFrom(ctx, eid, img, upid) == "no" {
		row = fmt.Sprintf("upstream already pulled, but %s was built from an older image (will re-patch)", sfx)
	}
	if row != "" {
		return row, false
	}
	if stale := staleIn(cl, conts, tag); len(stale) > 0 {
		return fmt.Sprintf("%s image is newer than what's running in: %s (will redeploy)", sfx, strings.Join(stale, " ")), false
	}
	return "", true
}

func shortDigest(d string) string {
	d = strings.TrimPrefix(d, "sha256:")
	return cut(d, 12)
}

// updateText is "1.2 → 1.3", or "1.2, new digest abcdef012345" when only the digest moved.
func updateText(u arcane.UpdateInfo) string {
	c, l := u.CurrentVersion, u.LatestVersion
	if l != "" && l != c {
		if c == "" {
			return l
		}
		return c + " → " + l
	}
	s := ""
	if c != "" {
		s = c + ", "
	}
	return s + "new digest " + shortDigest(u.LatestDigest)
}

type imageGroup struct {
	image string
	conts []arcane.Container
}

func groupByImage(cs []arcane.Container, keep func(arcane.Container) bool) []imageGroup {
	m := map[string][]arcane.Container{}
	for _, c := range cs {
		if c.Image != "" && keep(c) {
			m[c.Image] = append(m[c.Image], c)
		}
	}
	out := make([]imageGroup, 0, len(m))
	for img, l := range m {
		out = append(out, imageGroup{img, l})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].image < out[j].image })
	return out
}

func mapSlice[T, U any](in []T, f func(T) U) []U {
	out := make([]U, len(in))
	for i, v := range in {
		out[i] = f(v)
	}
	return out
}

// contRefMaker resolves a container's project ID and service, from the project's
// runtime services when listed, else from the compose labels.
func contRefMaker(pl []arcane.Project) func(arcane.Container) ContRef {
	byName := map[string]string{}
	type ps struct{ p, s string }
	byCont := map[string]ps{}
	for _, p := range pl {
		byName[p.Name] = p.ID
		if p.DirName != "" {
			byName[p.DirName] = p.ID
		}
		for _, rs := range p.RuntimeServices {
			if rs.ContainerID != "" {
				byCont[cut(rs.ContainerID, 12)] = ps{p.ID, rs.Name}
			}
		}
	}
	return func(c arcane.Container) ContRef {
		m := byCont[cut(c.ID, 12)]
		pid := m.p
		if pid == "" {
			pid = byName[c.Labels["com.docker.compose.project"]]
		}
		svc := c.Labels["com.docker.compose.service"]
		if svc == "" {
			svc = m.s
		}
		return ContRef{ID: c.ID, Name: c.Name(), ProjectID: pid, Service: svc}
	}
}

// staleIn lists containers in conts that exist in cl but don't run image ID want.
func staleIn(cl []arcane.Container, conts []ContRef, want string) []string {
	if want == "" || len(conts) == 0 {
		return nil
	}
	names := map[string]bool{}
	for _, c := range conts {
		names[c.Name] = true
	}
	var out []string
	for _, c := range cl {
		if names[c.Name()] && c.ImageID != want {
			out = append(out, c.Name())
		}
	}
	return out
}

// downIn lists containers in conts that exist in cl but aren't running.
func downIn(cl []arcane.Container, conts []ContRef) []string {
	names := map[string]bool{}
	for _, c := range conts {
		names[c.Name] = true
	}
	var out []string
	for _, c := range cl {
		st := strings.ToLower(c.State)
		if names[c.Name()] && st != "" && st != "running" {
			out = append(out, c.Name())
		}
	}
	return out
}
