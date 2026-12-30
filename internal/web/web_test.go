package web

import (
	"bufio"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"src.erdely.in/mike/arcane-update/internal/arcane"
	"src.erdely.in/mike/arcane-update/internal/engine"
	"src.erdely.in/mike/arcane-update/internal/notify"
	"src.erdely.in/mike/arcane-update/internal/version"
)

// fakeArcane is a tiny Arcane: one agent with one standalone container that has an
// update. (The engine's own tests cover the update logic; these cover the web.)
type fakeArcane struct {
	mu      sync.Mutex
	imageID string // what the container runs
	updated int
}

func (f *fakeArcane) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := func(v any) { _ = json.NewEncoder(w).Encode(map[string]any{"success": true, "data": v}) }
	p := strings.TrimPrefix(r.URL.Path, "/api")
	cont := func() map[string]any {
		m := map[string]any{"id": strings.Repeat("c", 64), "names": []string{"/app"}, "image": "docker.io/x/app:1",
			"imageId": f.imageID, "state": "running"}
		if f.imageID == "sha256:old" {
			m["updateInfo"] = map[string]any{"hasUpdate": true, "currentVersion": "1.0", "latestVersion": "1.1"}
		}
		return m
	}
	switch {
	case p == "/agents":
		out([]map[string]any{{"id": "j1", "name": "jupiter", "enabled": true}})
	case p == "/agents/j1/containers":
		if r.URL.Query().Get("updates") == "has_update" && f.imageID != "sha256:old" {
			out([]any{})
			return
		}
		out([]any{cont()})
	case strings.HasPrefix(p, "/agents/j1/containers/") && strings.HasSuffix(p, "/update"):
		f.imageID, f.updated = "sha256:new", f.updated+1
		out(arcane.UpdaterResult{Updated: 1})
	case strings.HasPrefix(p, "/agents/j1/containers/"):
		out(cont())
	case p == "/agents/j1/projects", p == "/agents/j1/images/patches":
		out([]any{})
	case p == "/agents/j1/images":
		out([]map[string]any{{"id": f.imageID, "repoTags": []string{"x/app:1"}}})
	case p == "/agents/j1/images/updates/check":
		out(map[string]any{})
	default:
		http.NotFound(w, r)
	}
}

type handlerTransport struct{ h http.Handler }

func (t handlerTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Body == nil {
		r.Body = http.NoBody
	}
	rec := httptest.NewRecorder()
	t.h.ServeHTTP(rec, r)
	return rec.Result(), nil
}

const proxyAddr = "192.0.2.10:4000" // the forward-auth proxy

type harness struct {
	t     *testing.T
	s     *Server
	h     http.Handler
	fake  *fakeArcane
	state string
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	fake := &fakeArcane{imageID: "sha256:old"}
	dir := t.TempDir()
	store, err := OpenStore(dir, 10)
	if err != nil {
		t.Fatal(err)
	}
	opt := engine.DefaultOptions()
	opt.PollInterval = time.Millisecond
	s, err := New(Config{
		Auth: Auth{Trusted: []netip.Prefix{netip.MustParsePrefix("192.0.2.10/32")}, UserHeader: "Remote-User",
			GroupsHeader: "Remote-Groups", Users: []string{"alice"}, Groups: []string{"arcane admins"}},
		NewClient: func() *arcane.Client {
			c := arcane.New("http://arcane.test", "k")
			c.HTTP = &http.Client{Transport: handlerTransport{fake}}
			return c
		},
		Base: opt, Store: store,
	})
	if err != nil {
		t.Fatal(err)
	}
	h, err := s.Handler()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Wait(5 * time.Second) })
	return &harness{t: t, s: s, h: h, fake: fake, state: dir}
}

// do sends a request as alice through the proxy (same-origin for POSTs).
func (hs *harness) do(method, path string, form url.Values, hdr ...string) *httptest.ResponseRecorder {
	var body *strings.Reader
	if form != nil {
		body = strings.NewReader(form.Encode())
	} else {
		body = strings.NewReader("")
	}
	r := httptest.NewRequest(method, "https://arcane-update.example"+path, body)
	r.RemoteAddr = proxyAddr
	r.Header.Set("Remote-User", "alice")
	if form != nil {
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	if method == http.MethodPost {
		r.Header.Set("Sec-Fetch-Site", "same-origin")
	}
	for i := 0; i+1 < len(hdr); i += 2 {
		if hdr[i+1] == "" {
			r.Header.Del(hdr[i])
		} else {
			r.Header.Set(hdr[i], hdr[i+1])
		}
	}
	w := httptest.NewRecorder()
	hs.h.ServeHTTP(w, r)
	return w
}

func (hs *harness) start() *Run {
	hs.t.Helper()
	w := hs.do("POST", "/runs", url.Values{"refresh": {"1"}, "fallback": {"ask"}})
	if w.Code != http.StatusSeeOther {
		hs.t.Fatalf("start: %d %s", w.Code, w.Body)
	}
	run := hs.s.find(strings.TrimPrefix(w.Header().Get("Location"), "/runs/"))
	if run == nil {
		hs.t.Fatalf("no run at %s", w.Header().Get("Location"))
	}
	return run
}

func waitPhase(t *testing.T, r *Run, want ...Phase) Phase {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		ph := r.snapshot().Phase
		for _, p := range want {
			if ph == p {
				return ph
			}
		}
		time.Sleep(2 * time.Millisecond)
	}
	snap := r.snapshot()
	for _, e := range snap.Events {
		t.Log(e.Kind, e.Text)
	}
	t.Fatalf("phase %s, want %v", snap.Phase, want)
	return ""
}

func waitOver(t *testing.T, r *Run) {
	t.Helper()
	select {
	case <-r.done:
	case <-time.After(5 * time.Second):
		t.Fatal("run did not finish")
	}
}

func TestAuth(t *testing.T) {
	hs := newHarness(t)
	for _, tc := range []struct {
		name string
		hdr  []string
		code int
	}{
		{"allowed user", nil, 200},
		{"no user header", []string{"Remote-User", ""}, 401},
		{"user not allowed", []string{"Remote-User", "mallory"}, 403},
		{"allowed group (Authentik style)", []string{"Remote-User", "bob", "Remote-Groups", "users|arcane admins"}, 200},
		{"other groups", []string{"Remote-User", "bob", "Remote-Groups", "users,admins"}, 403},
	} {
		if w := hs.do("GET", "/", nil, tc.hdr...); w.Code != tc.code {
			t.Errorf("%s: %d, want %d: %s", tc.name, w.Code, tc.code, w.Body)
		}
	}

	// headers from anywhere but the proxy aren't believed
	r := httptest.NewRequest("GET", "/", nil)
	r.RemoteAddr = "198.51.100.7:5555"
	r.Header.Set("Remote-User", "alice")
	w := httptest.NewRecorder()
	hs.h.ServeHTTP(w, r)
	if w.Code != 403 {
		t.Errorf("untrusted source: %d", w.Code)
	}

	// health checks need no auth
	r = httptest.NewRequest("GET", "/healthz", nil)
	r.RemoteAddr = "198.51.100.7:5555"
	w = httptest.NewRecorder()
	hs.h.ServeHTTP(w, r)
	if w.Code != 200 {
		t.Errorf("healthz: %d", w.Code)
	}
}

func TestCrossSitePostRejected(t *testing.T) {
	hs := newHarness(t)
	w := hs.do("POST", "/runs", url.Values{"fallback": {"ask"}}, "Sec-Fetch-Site", "cross-site")
	if w.Code != http.StatusForbidden {
		t.Fatalf("cross-site POST: %d", w.Code)
	}
	if len(hs.s.runs) != 0 {
		t.Fatal("cross-site POST started a run")
	}
}

func TestNoSeverityWithAutoPatch(t *testing.T) {
	hs := newHarness(t)
	if w := hs.do("POST", "/runs", url.Values{"fallback": {"ask"}, "autopatch": {"1"}}); w.Code != 400 {
		t.Fatalf("auto-patch with no severities: %d", w.Code)
	}
	w := hs.do("POST", "/runs", url.Values{"fallback": {"ask"}, "autopatch": {"1"}, "severity": {"critical", "high"}})
	run := hs.s.find(strings.TrimPrefix(w.Header().Get("Location"), "/runs/"))
	if run == nil || run.snapshot().Options.Severity != "critical,high" {
		t.Fatalf("severity not passed on: %d", w.Code)
	}
	run.Cancel()
	waitOver(t, run)
}

func TestScanChooseApply(t *testing.T) {
	hs := newHarness(t)
	run := hs.start()
	waitPhase(t, run, Choosing)

	page := hs.do("GET", "/runs/"+run.ID, nil).Body.String()
	for _, want := range []string{"docker.io/x/app:1", "1.0 → 1.1", `name="c" value="0"`, "Apply selected"} {
		if !strings.Contains(page, want) {
			t.Errorf("choice page lacks %q", want)
		}
	}
	// only one run at a time
	if w := hs.do("POST", "/runs", url.Values{"fallback": {"ask"}}); w.Code != http.StatusConflict {
		t.Errorf("second run: %d", w.Code)
	}
	if w := hs.do("POST", "/runs", url.Values{"fallback": {"ask"}}); !strings.Contains(w.Body.String(), `href="/runs/`+run.ID+`"`) {
		t.Error("conflict page doesn't link the active run")
	}
	if w := hs.do("POST", "/runs/"+run.ID+"/apply", url.Values{"action": {"apply"}, "c": {"7"}}); w.Code != 400 {
		t.Errorf("out-of-range pick: %d", w.Code)
	}

	if w := hs.do("POST", "/runs/"+run.ID+"/apply", url.Values{"action": {"apply"}, "c": {"0"}}); w.Code != http.StatusSeeOther {
		t.Fatalf("apply: %d %s", w.Code, w.Body)
	}
	waitOver(t, run)
	snap := run.snapshot()
	if snap.Phase != Done || snap.AppliedBy != "alice" {
		t.Fatalf("phase %s, applied by %q", snap.Phase, snap.AppliedBy)
	}
	if n := snap.Counts(); n[engine.OK] != 1 || n[engine.Fail] != 0 || hs.fake.updated != 1 {
		t.Fatalf("results %+v, updates %d", snap.Results, hs.fake.updated)
	}
	page = hs.do("GET", "/runs/"+run.ID, nil).Body.String()
	if !strings.Contains(page, "Summary") || strings.Contains(page, "Cancel run") {
		t.Error("finished page should show the summary and no cancel button")
	}

	// a new run may start now, and the history survives a restart
	if w := hs.do("GET", "/", nil); !strings.Contains(w.Body.String(), "Find updates") {
		t.Error("index doesn't offer a new run")
	}
	store, _ := OpenStore(hs.state, 10)
	runs, err := store.Load()
	if err != nil || len(runs) != 1 || runs[0].ID != run.ID || runs[0].Phase != Done || len(runs[0].Results) != 1 {
		t.Fatalf("saved runs: %v %+v", err, runs)
	}
}

func TestFinishWithoutChanges(t *testing.T) {
	hs := newHarness(t)
	run := hs.start()
	waitPhase(t, run, Choosing)
	hs.do("POST", "/runs/"+run.ID+"/apply", url.Values{"action": {"finish"}, "c": {"0"}})
	waitOver(t, run)
	snap := run.snapshot()
	if snap.Phase != Done || hs.fake.updated != 0 {
		t.Fatalf("phase %s, updates %d", snap.Phase, hs.fake.updated)
	}
	if len(snap.Results) != 1 || snap.Results[0].Detail != "ignored by alice" {
		t.Fatalf("results %+v", snap.Results)
	}
}

func TestCancelWhileChoosing(t *testing.T) {
	hs := newHarness(t)
	run := hs.start()
	waitPhase(t, run, Choosing)
	hs.do("POST", "/runs/"+run.ID+"/cancel", nil)
	waitOver(t, run)
	if ph := run.snapshot().Phase; ph != Cancelled || hs.fake.updated != 0 {
		t.Fatalf("phase %s, updates %d", ph, hs.fake.updated)
	}
}

func TestChoiceTimeout(t *testing.T) {
	hs := newHarness(t)
	hs.s.cfg.ChooseTimeout = 20 * time.Millisecond
	run := hs.start()
	waitOver(t, run)
	snap := run.snapshot()
	if snap.Phase != Done || hs.fake.updated != 0 || !strings.Contains(snap.Note, "no choice") {
		t.Fatalf("phase %s note %q updates %d", snap.Phase, snap.Note, hs.fake.updated)
	}
}

func TestConfirmInBrowser(t *testing.T) {
	hs := newHarness(t)
	run := newRun("alice", RunOptions{}, time.Now())
	hs.s.mu.Lock()
	hs.s.runs = append(hs.s.runs, run)
	hs.s.mu.Unlock()

	got := make(chan bool)
	go func() { got <- run.Confirm(context.Background(), "Switch to unpatched?") }()
	deadline := time.Now().Add(5 * time.Second)
	for run.snapshot().Question == "" && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	page := hs.do("GET", "/runs/"+run.ID, nil).Body.String()
	if !strings.Contains(page, "Switch to unpatched?") || !strings.Contains(page, `value="yes"`) {
		t.Fatal("question not shown")
	}
	if w := hs.do("POST", "/runs/"+run.ID+"/answer", url.Values{"answer": {"yes"}}); w.Code != http.StatusSeeOther {
		t.Fatalf("answer: %d", w.Code)
	}
	if !<-got {
		t.Fatal("Confirm returned no")
	}
	if w := hs.do("POST", "/runs/"+run.ID+"/answer", url.Values{"answer": {"no"}}); w.Code != http.StatusConflict {
		t.Fatalf("answer with no question: %d", w.Code)
	}

	// a cancelled run stops waiting (and says no)
	ctx, cancel := context.WithCancel(context.Background())
	go func() { got <- run.Confirm(ctx, "again?") }()
	cancel()
	if <-got {
		t.Fatal("cancelled Confirm returned yes")
	}
}

func TestEventStream(t *testing.T) {
	hs := newHarness(t)
	run := hs.start()
	waitPhase(t, run, Choosing)
	hs.do("POST", "/runs/"+run.ID+"/apply", url.Values{"action": {"apply"}, "c": {"0"}})
	waitOver(t, run)

	all := run.snapshot().Events
	w := hs.do("GET", "/runs/"+run.ID+"/events?after=2", nil)
	if ct := w.Header().Get("Content-Type"); ct != "text/event-stream" {
		t.Fatalf("content type %q", ct)
	}
	var seqs []int
	end := false
	sc := bufio.NewScanner(w.Body)
	for sc.Scan() {
		line := sc.Text()
		if line == "event: end" {
			end = true
		}
		if d, ok := strings.CutPrefix(line, "data: "); ok && !end {
			var e Event
			if err := json.Unmarshal([]byte(d), &e); err != nil {
				t.Fatal(err)
			}
			seqs = append(seqs, e.Seq)
		}
	}
	if !end || len(seqs) != len(all)-2 || seqs[0] != 3 {
		t.Fatalf("streamed %v (end %v) of %d events", seqs, end, len(all))
	}
	// Last-Event-ID wins (browser reconnect)
	w = hs.do("GET", "/runs/"+run.ID+"/events?after=0", nil, "Last-Event-ID", "5")
	if !strings.Contains(w.Body.String(), "id: 6\n") || strings.Contains(w.Body.String(), "id: 5\n") {
		t.Fatal("Last-Event-ID ignored")
	}
}

func TestInterruptedRunsAreCancelledOnLoad(t *testing.T) {
	dir := t.TempDir()
	store, _ := OpenStore(dir, 2)
	for i, ph := range []Phase{Done, Applying, Done} {
		r := newRun("alice", RunOptions{}, time.Date(2026, 1, 1, 0, 0, i, 0, time.UTC))
		r.Phase = ph
		if err := store.Save(r); err != nil {
			t.Fatal(err)
		}
	}
	runs, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	if len(runs) != 2 || runs[1].Phase != Cancelled || runs[1].Note == "" {
		t.Fatalf("loaded %+v", runs)
	}
	if files, _ := filepath.Glob(filepath.Join(dir, "runs", "*.json")); len(files) != 2 {
		t.Fatalf("pruning left %d files", len(files))
	}
}

func TestNoAuth(t *testing.T) {
	a, err := authFrom(serveFlags{noAuth: true, noAuthUser: "tester", trusted: "nonsense"})
	if err != nil {
		t.Fatal(err)
	}
	hs := newHarness(t)
	hs.s.cfg.Auth = a
	h, err := hs.s.Handler()
	if err != nil {
		t.Fatal(err)
	}
	hs.h = h
	// from anywhere, with no headers
	r := httptest.NewRequest("GET", "/", nil)
	r.RemoteAddr = "198.51.100.7:5555"
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != 200 || !strings.Contains(w.Body.String(), "no auth") || !strings.Contains(w.Body.String(), "tester") {
		t.Fatalf("no-auth index: %d", w.Code)
	}
	run := hs.start()
	if run.User != "tester" {
		t.Errorf("run user %q", run.User)
	}
	// still no cross-site POSTs
	if w := hs.do("POST", "/runs/"+run.ID+"/cancel", nil, "Sec-Fetch-Site", "cross-site"); w.Code != http.StatusForbidden {
		t.Errorf("cross-site POST with no-auth: %d", w.Code)
	}
	run.Cancel()
	waitOver(t, run)

	if loopbackOnly(":8080") || loopbackOnly("0.0.0.0:8080") || !loopbackOnly("127.0.0.1:8080") || !loopbackOnly("[::1]:80") || !loopbackOnly("localhost:1") {
		t.Error("loopbackOnly")
	}
}

func TestAuthConfig(t *testing.T) {
	base := serveFlags{trusted: "10.0.0.0/8, 172.30.0.5", userHeader: "Remote-User"}
	if _, err := authFrom(base); err == nil {
		t.Error("no allow-list accepted")
	}
	f := base
	f.groups = "arcane admins,ops"
	a, err := authFrom(f)
	if err != nil {
		t.Fatal(err)
	}
	if len(a.Trusted) != 2 || !a.trusted("172.30.0.5:1") || !a.trusted("[::ffff:10.1.2.3]:1") || a.trusted("172.30.0.6:1") {
		t.Errorf("trusted %v", a.Trusted)
	}
	if len(a.Groups) != 2 || a.Groups[0] != "arcane admins" {
		t.Errorf("groups %q", a.Groups)
	}
	f.trusted = "nonsense"
	if _, err := authFrom(f); err == nil {
		t.Error("bad CIDR accepted")
	}
}

func TestMain(m *testing.M) {
	os.Setenv("TZ", "UTC")
	os.Exit(m.Run())
}

func TestHealthURL(t *testing.T) {
	for in, want := range map[string]string{
		":8080":         "http://127.0.0.1:8080/healthz",
		"0.0.0.0:9000":  "http://127.0.0.1:9000/healthz",
		"[::]:80":       "http://127.0.0.1:80/healthz",
		"10.0.0.5:8080": "http://10.0.0.5:8080/healthz",
		"[::1]:8080":    "http://[::1]:8080/healthz",
		"nonsense":      "http://127.0.0.1:8080/healthz",
	} {
		if got := healthURL(in); got != want {
			t.Errorf("healthURL(%q) = %q, want %q", in, got, want)
		}
	}
}

// ntfySink collects what would have been published.
type ntfySink struct {
	mu  sync.Mutex
	got []notify.Message
}

func (k *ntfySink) RoundTrip(r *http.Request) (*http.Response, error) {
	var m notify.Message
	_ = json.NewDecoder(r.Body).Decode(&m)
	k.mu.Lock()
	k.got = append(k.got, m)
	k.mu.Unlock()
	return &http.Response{StatusCode: 200, Body: http.NoBody, Header: http.Header{}}, nil
}

func (k *ntfySink) msgs() []notify.Message {
	k.mu.Lock()
	defer k.mu.Unlock()
	return append([]notify.Message(nil), k.got...)
}

func withNtfy(t *testing.T, hs *harness) *ntfySink {
	n, err := notify.New(notify.Config{Topic: "https://ntfy.example/arcane"})
	if err != nil {
		t.Fatal(err)
	}
	k := &ntfySink{}
	n.HTTP = &http.Client{Transport: k}
	hs.s.cfg.Notify, hs.s.cfg.PublicURL = n, "https://arcane-update.example/"
	return k
}

func schedule(t *testing.T, mode string) *Schedule {
	f := serveFlags{schedule: "@daily", scheduleMode: mode, scheduleFall: "never", scheduleWait: time.Hour}
	sc, err := scheduleFrom(f, engine.DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	return sc
}

func (hs *harness) latest() *Run {
	hs.s.mu.Lock()
	defer hs.s.mu.Unlock()
	if len(hs.s.runs) == 0 {
		hs.t.Fatal("no runs")
	}
	return hs.s.runs[0]
}

func TestScheduledApply(t *testing.T) {
	hs := newHarness(t)
	k := withNtfy(t, hs)
	hs.s.cfg.Schedule = schedule(t, ModeApply)
	hs.s.runScheduled()
	run := hs.latest()
	waitOver(t, run)
	snap := run.snapshot()
	if snap.Phase != Done || snap.Trigger != TriggerSchedule || snap.AppliedBy != TriggerSchedule || hs.fake.updated != 1 {
		t.Fatalf("phase %s trigger %q applied by %q updates %d", snap.Phase, snap.Trigger, snap.AppliedBy, hs.fake.updated)
	}
	m := k.msgs()
	if len(m) != 1 || m[0].Title != "arcane-update: 1 updated" || m[0].Click != "https://arcane-update.example/runs/"+run.ID {
		t.Fatalf("notifications %+v", m)
	}
	if page := hs.do("GET", "/runs/"+run.ID, nil).Body.String(); !strings.Contains(page, "Started by the schedule") {
		t.Error("run page doesn't say the schedule started it")
	}
	if page := hs.do("GET", "/", nil).Body.String(); !strings.Contains(page, "<code>@daily</code>") || !strings.Contains(page, "ntfy https://ntfy.example/arcane") {
		t.Error("index doesn't show the schedule and notifications")
	}
}

func TestScheduledPlanWaitsAndNotifies(t *testing.T) {
	hs := newHarness(t)
	k := withNtfy(t, hs)
	hs.s.cfg.Schedule = schedule(t, ModePlan)
	hs.s.runScheduled()
	run := hs.latest()
	waitPhase(t, run, Choosing)
	deadline := time.Now().Add(5 * time.Second)
	for len(k.msgs()) == 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	m := k.msgs()
	if len(m) != 1 || !strings.Contains(m[0].Title, "1 update(s) waiting for your choice") || !strings.Contains(m[0].Message, "x/app:1 (1.0 → 1.1)") {
		t.Fatalf("waiting notification %+v", m)
	}
	// someone declines: no second notification saying the same thing
	hs.do("POST", "/runs/"+run.ID+"/apply", url.Values{"action": {"finish"}})
	waitOver(t, run)
	if m := k.msgs(); len(m) != 1 || hs.fake.updated != 0 {
		t.Fatalf("after declining: %+v, updates %d", m, hs.fake.updated)
	}
}

func TestScheduledRunSkippedWhileBusy(t *testing.T) {
	hs := newHarness(t)
	k := withNtfy(t, hs)
	hs.s.cfg.Schedule = schedule(t, ModeApply)
	manual := hs.start()
	waitPhase(t, manual, Choosing)
	hs.s.runScheduled()
	if hs.latest() != manual {
		t.Fatal("a scheduled run started while another was going")
	}
	if m := k.msgs(); len(m) != 1 || m[0].Title != "arcane-update: scheduled run skipped" || !strings.Contains(m[0].Message, "still in progress") {
		t.Fatalf("notifications %+v", m)
	}
	manual.Cancel()
	waitOver(t, manual)
}

func TestManualRunNotifications(t *testing.T) {
	hs := newHarness(t)
	k := withNtfy(t, hs)
	run := hs.start()
	waitPhase(t, run, Choosing)
	if len(k.msgs()) != 0 {
		t.Fatal("manual runs shouldn't notify while someone is choosing")
	}
	hs.do("POST", "/runs/"+run.ID+"/apply", url.Values{"action": {"finish"}})
	waitOver(t, run)
	if m := k.msgs(); len(m) != 0 {
		t.Fatalf("declined manual run notified: %+v", m)
	}
	hs.fake.mu.Lock()
	hs.fake.imageID = "sha256:old"
	hs.fake.mu.Unlock()
	run = hs.start()
	waitPhase(t, run, Choosing)
	hs.do("POST", "/runs/"+run.ID+"/apply", url.Values{"action": {"apply"}, "c": {"0"}})
	waitOver(t, run)
	if m := k.msgs(); len(m) != 1 || m[0].Title != "arcane-update: 1 updated" {
		t.Fatalf("applied manual run: %+v", m)
	}
}

func TestScheduleFlags(t *testing.T) {
	if sc, err := scheduleFrom(serveFlags{}, engine.DefaultOptions()); sc != nil || err != nil {
		t.Fatal("no schedule should be nil")
	}
	ok := serveFlags{schedule: "30 4 * * *", scheduleMode: "apply", scheduleFall: "always", scheduleWait: time.Hour, scheduleAgents: "earth,pluto"}
	sc, err := scheduleFrom(ok, engine.DefaultOptions())
	if err != nil || sc.Mode != ModeApply || sc.Options.Fallback != engine.FallbackAlways || len(sc.Options.Agents) != 2 || !sc.Options.Refresh {
		t.Fatalf("%+v %v", sc, err)
	}
	for _, mut := range []func(*serveFlags){
		func(f *serveFlags) { f.schedule = "every day" },
		func(f *serveFlags) { f.scheduleMode = "yolo" },
		func(f *serveFlags) { f.scheduleFall = "ask" }, // nobody to ask in apply mode
		func(f *serveFlags) { f.scheduleFall = "maybe" },
		func(f *serveFlags) { f.scheduleWait = 0 },
	} {
		f := ok
		mut(&f)
		if _, err := scheduleFrom(f, engine.DefaultOptions()); err == nil {
			t.Errorf("accepted %+v", f)
		}
	}
	f := ok
	f.scheduleMode, f.scheduleFall = "plan", "ask"
	if _, err := scheduleFrom(f, engine.DefaultOptions()); err != nil {
		t.Errorf("plan mode with ask: %v", err)
	}
}

// Every serve flag (and its ARCANE_UPDATE_ variable) is in the man page.
func TestManPageCoversServe(t *testing.T) {
	b, err := os.ReadFile("../../man/arcane-update.1")
	if err != nil {
		t.Fatal(err)
	}
	man := strings.ReplaceAll(string(b), `\-`, "-")
	for _, fl := range regexp.MustCompile(`--[a-z][a-z-]+`).FindAllString(serveUsage, -1) {
		if fl == "--help" || fl == "--version" {
			continue
		}
		v := "ARCANE_UPDATE_" + strings.ToUpper(strings.ReplaceAll(fl[2:], "-", "_"))
		if !strings.Contains(man, fl) {
			t.Errorf("man page lacks %s", fl)
		}
		if strings.HasPrefix(fl, "--ntfy-") {
			continue // documented as ARCANE_UPDATE_NTFY_TOPIC etc., same names
		}
		if !strings.Contains(man, v) {
			t.Errorf("man page lacks %s", v)
		}
	}
}

func TestIconsAndLogo(t *testing.T) {
	hs := newHarness(t)
	for path, ct := range map[string]string{
		"/favicon.ico":                 "image/",
		"/static/logo.svg":             "image/svg+xml",
		"/static/apple-touch-icon.png": "image/png",
	} {
		w := hs.do("GET", path, nil)
		if w.Code != 200 || !strings.HasPrefix(w.Header().Get("Content-Type"), ct) || w.Body.Len() == 0 {
			t.Errorf("%s: %d %q (%d bytes)", path, w.Code, w.Header().Get("Content-Type"), w.Body.Len())
		}
	}
	page := hs.do("GET", "/", nil).Body.String()
	for _, want := range []string{`<link rel="icon" href="/static/logo.svg"`, `href="/favicon.ico"`, `class="brand"><img src="/static/logo.svg"`} {
		if !strings.Contains(page, want) {
			t.Errorf("page lacks %s", want)
		}
	}
}

func TestVersionShown(t *testing.T) {
	hs := newHarness(t)
	want := "arcane-update " + version.String()
	if page := hs.do("GET", "/", nil).Body.String(); !strings.Contains(page, "<footer>"+want+"</footer>") {
		t.Errorf("index has no version footer:\n%s", page)
	}
	run := hs.start()
	waitPhase(t, run, Choosing)
	if ev := run.snapshot().Events; len(ev) == 0 || ev[0].Text != want {
		t.Errorf("first log line: %+v", ev)
	}
	if page := hs.do("GET", "/runs/"+run.ID, nil).Body.String(); !strings.Contains(page, "<footer>"+want+"</footer>") {
		t.Error("run page has no version footer")
	}
}

// The "Find updates" form starts out as it was last used in this browser.
func TestFormRemembered(t *testing.T) {
	hs := newHarness(t)
	page := hs.do("GET", "/", nil).Body.String()
	for _, want := range []string{`name="agent" value="j1" checked`, `name="known" value="j1"`, `name="refresh" value="1" checked`,
		`name="severity" value="low" checked`, `<option value="ask" selected>`, `name="yes" value="1" >`} {
		if !strings.Contains(page, want) {
			t.Errorf("fresh form lacks %s", want)
		}
	}

	w := hs.do("POST", "/runs", url.Values{"known": {"j1", "gone"}, "agent": {"gone"}, "autopatch": {"1"},
		"severity": {"critical", "high"}, "fallback": {"never"}})
	if w.Code != http.StatusSeeOther {
		t.Fatalf("start: %d %s", w.Code, w.Body)
	}
	waitOver(t, hs.s.find(strings.TrimPrefix(w.Header().Get("Location"), "/runs/")))
	var ck *http.Cookie
	for _, c := range w.Result().Cookies() {
		if c.Name == prefsCookie {
			ck = c
		}
	}
	if ck == nil || !ck.HttpOnly || !ck.Secure || ck.SameSite != http.SameSiteLaxMode || ck.MaxAge < 86400 {
		t.Fatalf("prefs cookie: %+v", ck)
	}
	if v, _ := url.ParseQuery(ck.Value); !slices.Equal(v["skip"], []string{"j1"}) || v.Get("yes") != "0" {
		t.Errorf("prefs cookie value: %v", v)
	}
	page = hs.do("GET", "/", nil, "Cookie", ck.Name+"="+ck.Value).Body.String()
	for _, want := range []string{`name="agent" value="j1">`, `name="refresh" value="1" >`, `name="autopatch" value="1" checked`,
		`name="severity" value="high" checked`, `name="severity" value="low" >`, `<option value="never" selected>`, `<option value="ask">`} {
		if !strings.Contains(page, want) {
			t.Errorf("remembered form lacks %s", want)
		}
	}

	// junk in the cookie keeps the defaults
	page = hs.do("GET", "/", nil, "Cookie", prefsCookie+"=fallback=rm%20-rf&severity=evil&refresh=maybe").Body.String()
	for _, want := range []string{`<option value="ask" selected>`, `name="refresh" value="1" checked`, `name="agent" value="j1" checked`} {
		if !strings.Contains(page, want) {
			t.Errorf("form with a junk cookie lacks %s", want)
		}
	}
	if strings.Contains(page, "evil") || strings.Contains(page, `name="severity" value="low" checked`) {
		t.Error("junk severity used")
	}
}

// "apply everything found without asking" is the CLI's --yes.
func TestApplyWithoutAsking(t *testing.T) {
	hs := newHarness(t)
	w := hs.do("POST", "/runs", url.Values{"refresh": {"1"}, "fallback": {"ask"}, "yes": {"1"}})
	if w.Code != http.StatusSeeOther {
		t.Fatalf("start: %d %s", w.Code, w.Body)
	}
	run := hs.s.find(strings.TrimPrefix(w.Header().Get("Location"), "/runs/"))
	waitOver(t, run)
	snap := run.snapshot()
	if snap.Phase != Done || snap.AppliedBy != "alice" || hs.fake.updated != 1 {
		t.Fatalf("phase %s, applied by %q, %d updated", snap.Phase, snap.AppliedBy, hs.fake.updated)
	}
	if !snap.Options.Yes || snap.Options.Fallback != engine.FallbackAlways {
		t.Errorf("options: %+v", snap.Options)
	}
	var sawChoosing, sawNote bool
	for _, e := range snap.Events {
		sawChoosing = sawChoosing || (e.Kind == "phase" && e.Text == string(Choosing))
		sawNote = sawNote || strings.Contains(e.Text, "applying them all without asking")
	}
	if sawChoosing || !sawNote {
		t.Errorf("choosing: %v, note: %v", sawChoosing, sawNote)
	}
	if page := hs.do("GET", "/runs/"+run.ID, nil).Body.String(); !strings.Contains(page, "applies everything found without asking") {
		t.Error("run page doesn't say it applied without asking")
	}
}

// The run page's parts the layout and the follow toggle rely on.
func TestRunPageLayout(t *testing.T) {
	hs := newHarness(t)
	run := hs.start()
	waitPhase(t, run, Choosing)
	page := hs.do("GET", "/runs/"+run.ID, nil).Body.String()
	order := []string{`<div class="runpage">`, `<div class="runtop">`, `Apply selected`, `<section class="logbox">`,
		`id="follow" checked`, `id="expand"`, `<ol id="log"`, `class="runlinks"`, `</div>`, `<footer>`}
	at := 0
	for _, want := range order {
		i := strings.Index(page[at:], want)
		if i < 0 {
			t.Fatalf("run page lacks %s after offset %d", want, at)
		}
		at += i + len(want)
	}
}
