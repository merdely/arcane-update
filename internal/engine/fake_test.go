package engine

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"src.erdely.in/mike/arcane-update/internal/arcane"
	"src.erdely.in/mike/arcane-update/internal/imageref"
)

// fake is an in-memory Arcane server with one agent ("j1", named "jupiter").
type fake struct {
	t  *testing.T
	mu sync.Mutex

	images   map[string]string // normalized ref → image ID
	registry map[string]string // normalized ref → image ID a pull produces
	digests  map[string]string // normalized ref → registry digest
	conts    []arcane.Container
	projects []*fakeProject
	vulns    map[string][]arcane.Vulnerability // image ID → findings (default: one fixable)
	patches  []arcane.PatchRecord              // newest first
	created  map[string]string                 // container ID → Config.Image (when the list shows something else)
	tags     map[string][]string               // repository → its registry tags
	tagErr   error                             // listing tags fails
	listed   []string                          // repositories whose tags were listed
	ui       *testUI

	// knobs
	failPatch    bool // patch records end up failed
	brokenDeploy bool // deploys change nothing (unless force-recreate)
	forceBroken  bool // force-recreate changes nothing either
	deployErr    bool // deploys work but stream an error frame
	updaterFail  bool // updater runs fail per item

	deploys []string // "pid:action" (+ ":force")
	calls   []string // "METHOD path"
	seq     int
}

type fakeProject struct {
	ID, Name, Compose string
}

func newFake(t *testing.T) *fake {
	return &fake{t: t, images: map[string]string{}, registry: map[string]string{}, digests: map[string]string{},
		vulns: map[string][]arcane.Vulnerability{}, created: map[string]string{}}
}

func (f *fake) image(ref, id string)    { f.images[imageref.Normalize(ref)] = id }
func (f *fake) upstream(ref, id string) { f.registry[imageref.Normalize(ref)] = id }

func (f *fake) container(name, ref, project, service string, upd *arcane.UpdateInfo) {
	id := fmt.Sprintf("%s%064d", name, len(f.conts))[:64]
	c := arcane.Container{ID: id, Names: []string{"/" + name}, Image: ref, ImageID: f.images[imageref.Normalize(ref)],
		State: "running", Labels: map[string]string{}, UpdateInfo: upd}
	if project != "" {
		c.Labels["com.docker.compose.project"] = project
		c.Labels["com.docker.compose.service"] = service
	}
	f.conts = append(f.conts, c)
}

func (f *fake) project(id, name, compose string) {
	f.projects = append(f.projects, &fakeProject{ID: id, Name: name, Compose: compose})
}

func (f *fake) cont(name string) arcane.Container {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, c := range f.conts {
		if c.Name() == name {
			return c
		}
	}
	f.t.Fatalf("no container %s", name)
	return arcane.Container{}
}

func (f *fake) compose(pid string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, p := range f.projects {
		if p.ID == pid {
			return p.Compose
		}
	}
	return ""
}

func (f *fake) refOf(id string) string {
	for r, i := range f.images {
		if i == id && !strings.HasSuffix(r, "-patched") {
			return r
		}
	}
	for r, i := range f.images {
		if i == id {
			return r
		}
	}
	return ""
}

var svcRe = regexp.MustCompile(`^  ([\w-]+):\s*$`)
var imgRe = regexp.MustCompile(`image:\s*["']?([^"'\s]+)`)

// deploy recreates the project's containers from its compose file.
func (f *fake) deploy(p *fakeProject) {
	svc := ""
	refs := map[string]string{}
	for _, l := range strings.Split(p.Compose, "\n") {
		if m := svcRe.FindStringSubmatch(l); m != nil {
			svc = m[1]
		}
		if m := imgRe.FindStringSubmatch(l); m != nil && svc != "" {
			refs[svc] = m[1]
		}
	}
	for i := range f.conts {
		c := &f.conts[i]
		if c.Labels["com.docker.compose.project"] != p.Name {
			continue
		}
		if r, ok := refs[c.Labels["com.docker.compose.service"]]; ok {
			c.Image, c.ImageID, c.State = r, f.images[imageref.Normalize(r)], "running"
			c.UpdateInfo = nil
		}
	}
}

func (f *fake) pull(ref string) {
	n := imageref.Normalize(ref)
	if id, ok := f.registry[n]; ok {
		f.images[n] = id
	}
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "data": v})
}

func (f *fake) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, r.Method+" "+r.URL.Path)
	if r.Header.Get("X-API-Key") != "k" {
		http.Error(w, `{"detail":"unauthorized"}`, 401)
		return
	}
	p := strings.TrimPrefix(r.URL.Path, "/api")
	q := r.URL.Query()
	var body map[string]any
	_ = json.NewDecoder(r.Body).Decode(&body)
	seg := strings.Split(strings.Trim(p, "/"), "/")
	switch {
	case p == "/agents":
		writeJSON(w, []map[string]any{{"id": "j1", "name": "jupiter", "enabled": true}})
	case len(seg) < 3 || seg[0] != "agents" || seg[1] != "j1":
		http.NotFound(w, r)
	default:
		f.agent(w, r, seg[2:], q, body)
	}
}

func (f *fake) agent(w http.ResponseWriter, r *http.Request, seg []string, q map[string][]string, body map[string]any) {
	get := func(k string) string {
		if v := q[k]; len(v) > 0 {
			return v[0]
		}
		return ""
	}
	path := strings.Join(seg, "/")
	switch {
	case path == "containers" && r.Method == "GET":
		out := []arcane.Container{}
		for _, c := range f.conts {
			if get("updates") == "has_update" && (c.UpdateInfo == nil || !c.UpdateInfo.HasUpdate) {
				continue
			}
			out = append(out, c)
		}
		writeJSON(w, out)
	case len(seg) == 2 && seg[0] == "containers" && r.Method == "GET":
		for _, c := range f.conts {
			if c.ID == seg[1] {
				ref := c.Image
				if r, ok := f.created[c.ID]; ok {
					ref = r
				}
				writeJSON(w, map[string]any{"id": c.ID, "image": c.ImageID, "config": map[string]any{"image": ref}})
				return
			}
		}
		http.NotFound(w, r)
	case len(seg) == 3 && seg[0] == "containers" && seg[2] == "update":
		writeJSON(w, f.update([]string{seg[1]}))
	case path == "updater/run":
		var ids []string
		for _, v := range body["resourceIds"].([]any) {
			ids = append(ids, v.(string))
		}
		writeJSON(w, f.update(ids))
	case path == "projects":
		out := []map[string]any{}
		for _, p := range f.projects {
			out = append(out, map[string]any{"id": p.ID, "name": p.Name})
		}
		writeJSON(w, out)
	case len(seg) == 3 && seg[0] == "projects" && seg[2] == "compose":
		for _, p := range f.projects {
			if p.ID == seg[1] {
				writeJSON(w, map[string]any{"id": p.ID, "name": p.Name, "composeContent": p.Compose})
				return
			}
		}
		http.NotFound(w, r)
	case len(seg) == 2 && seg[0] == "projects" && r.Method == "PATCH":
		for _, p := range f.projects {
			if p.ID == seg[1] {
				p.Compose = body["composeContent"].(string)
				writeJSON(w, map[string]any{"id": p.ID})
				return
			}
		}
		http.NotFound(w, r)
	case len(seg) == 3 && seg[0] == "projects" && seg[2] == "deploy":
		var proj *fakeProject
		for _, p := range f.projects {
			if p.ID == seg[1] {
				proj = p
			}
		}
		force := body["forceRecreate"] == true
		tag := seg[1] + ":" + get("action")
		if force {
			tag += ":force"
		}
		f.deploys = append(f.deploys, tag)
		if get("action") == "redeploy" {
			for _, l := range imgRe.FindAllStringSubmatch(proj.Compose, -1) {
				f.pull(l[1])
			}
		}
		if (!f.brokenDeploy || force) && !(force && f.forceBroken) {
			f.deploy(proj)
		}
		fmt.Fprintln(w, `{"log":"deploying"}`)
		if f.deployErr && !force {
			fmt.Fprintln(w, `{"error":"failed to deploy project: container media-flaresolverr-route-add-1 exited (0)"}`)
			return
		}
		fmt.Fprintln(w, `{"done":true}`)
	case path == "images" && r.Method == "GET":
		out := []arcane.Image{}
		s := strings.ToLower(get("search"))
		for ref, id := range f.images {
			if s == "" || strings.Contains(ref, imageref.Name(s)) {
				out = append(out, arcane.Image{ID: id, RepoTags: []string{ref}})
			}
		}
		writeJSON(w, out)
	case path == "images/pull":
		f.pull(body["imageName"].(string))
		fmt.Fprintln(w, `{"status":"Pulling"}`)
		fmt.Fprintln(w, `{"done":true}`)
	case path == "images/updates/check" && get("action") == "all":
		writeJSON(w, map[string]any{})
	case path == "images/updates/check":
		ref := imageref.Normalize(get("imageRef"))
		local, latest := f.images[ref], f.registry[ref]
		writeJSON(w, arcane.UpdateInfo{HasUpdate: local != "" && latest != "" && local != latest,
			LatestDigest: f.digests[ref], CurrentDigest: map[bool]string{true: f.digests[ref]}[local != "" && local == latest]})
	case len(seg) == 4 && seg[0] == "images" && seg[2] == "vulnerabilities":
		vs, ok := f.vulns[seg[1]]
		if !ok {
			vs = []arcane.Vulnerability{{VulnerabilityID: "CVE-1", PkgName: "openssl", Class: "os-pkgs", FixedVersion: "3.0.9", Severity: "HIGH"}}
		}
		switch seg[3] {
		case "scan":
			writeJSON(w, map[string]any{"imageId": seg[1], "status": "completed"})
		case "summary":
			writeJSON(w, map[string]any{"imageId": seg[1], "status": "completed", "summary": map[string]int{"total": len(vs)}})
		case "list":
			writeJSON(w, vs)
		}
	case path == "images/patches":
		out := []arcane.PatchRecord{}
		for _, p := range f.patches {
			if s := get("search"); s == "" || strings.Contains(p.OriginalRef+p.PatchedRef, s) {
				out = append(out, p)
			}
		}
		writeJSON(w, out)
	case len(seg) == 3 && seg[0] == "images" && seg[2] == "patch":
		ref := f.refOf(seg[1])
		pref := imageref.Patched(ref, "patched")
		f.seq++
		rec := arcane.PatchRecord{ID: fmt.Sprint("p", f.seq), OriginalRef: ref, OriginalImageID: seg[1], PatchedRef: pref,
			CreatedAt: time.Now().Format(time.RFC3339)}
		if f.failPatch {
			rec.Status = "failed"
			rec.Error = new("copa exploded")
		} else {
			rec.Status, rec.PackagesUpdated = "completed", new(4)
			f.images[imageref.Normalize(pref)] = fmt.Sprintf("sha256:patched%d-of-%s", f.seq, seg[1])
		}
		f.patches = append([]arcane.PatchRecord{rec}, f.patches...)
		writeJSON(w, rec)
	default:
		f.t.Logf("fake: unhandled %s %s", r.Method, r.URL)
		http.NotFound(w, r)
	}
}

// update is the updater: pull each container's image and recreate it.
func (f *fake) update(ids []string) arcane.UpdaterResult {
	var res arcane.UpdaterResult
	for _, id := range ids {
		for i := range f.conts {
			c := &f.conts[i]
			if c.ID != id {
				continue
			}
			if f.updaterFail {
				res.Failed++
				res.Items = append(res.Items, arcane.UpdaterItem{ResourceID: id, ResourceName: c.Name(), Status: "failed", Error: "no update available for " + c.Image})
				continue
			}
			f.pull(c.Image)
			// compose services: every replica of the service is recreated
			for j := range f.conts {
				o := &f.conts[j]
				if o.ID == c.ID || (c.Labels["com.docker.compose.service"] != "" &&
					o.Labels["com.docker.compose.project"] == c.Labels["com.docker.compose.project"] &&
					o.Labels["com.docker.compose.service"] == c.Labels["com.docker.compose.service"]) {
					o.ImageID, o.UpdateInfo = f.images[imageref.Normalize(o.Image)], nil
				}
			}
			res.Updated++
		}
	}
	return res
}

// handlerTransport serves requests in-process (no sockets needed).
type handlerTransport struct{ h http.Handler }

func (t handlerTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Body == nil {
		r.Body = http.NoBody
	}
	rec := httptest.NewRecorder()
	t.h.ServeHTTP(rec, r)
	return rec.Result(), nil
}

// testUI records what the engine says.
type testUI struct {
	mu      sync.Mutex
	lines   []string
	confirm bool
}

func (u *testUI) add(s string)  { u.mu.Lock(); u.lines = append(u.lines, s); u.mu.Unlock() }
func (u *testUI) Info(m string) { u.add("info: " + m) }
func (u *testUI) Warn(m string) { u.add("warn: " + m) }
func (u *testUI) Step(ctx context.Context, title string, fn func(context.Context) error) error {
	u.add("step: " + title)
	return fn(ctx)
}
func (u *testUI) Confirm(_ context.Context, q string) bool { u.add("confirm: " + q); return u.confirm }
func (u *testUI) Record(r Result) {
	u.add(fmt.Sprintf("record: %s %s %s", r.Status, r.Target, r.Detail))
}

// run discovers and applies everything against f.
func (f *fake) run(opt Options) (*Engine, []Candidate) {
	c := arcane.New("http://arcane.test", "k")
	c.HTTP = &http.Client{Transport: handlerTransport{f}}
	opt.PollInterval = time.Millisecond
	ui := &testUI{}
	f.ui = ui
	e := New(c, opt, ui)
	e.Tags = func(_ context.Context, ref string) ([]string, error) {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.listed = append(f.listed, imageref.Repo(ref))
		if f.tagErr != nil {
			return nil, f.tagErr
		}
		return f.tags[imageref.Repo(ref)], nil
	}
	ctx := context.Background()
	agents, err := e.AgentList(ctx)
	if err != nil {
		f.t.Fatal(err)
	}
	cands := e.Discover(ctx, agents)
	e.Apply(ctx, cands)
	f.t.Cleanup(func() {
		if f.t.Failed() {
			for _, l := range ui.lines {
				f.t.Log(l)
			}
		}
	})
	return e, cands
}

func (f *fake) uiLines() []string {
	f.ui.mu.Lock()
	defer f.ui.mu.Unlock()
	return append([]string(nil), f.ui.lines...)
}
