// Package web is arcane-update's web UI ("arcane-update serve"): the same find →
// choose → apply flow as the command line, in a browser, behind a forward-auth proxy.
package web

import (
	"bytes"
	"context"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"src.erdely.in/mike/arcane-update/internal/arcane"
	"src.erdely.in/mike/arcane-update/internal/engine"
	"src.erdely.in/mike/arcane-update/internal/notify"
	"src.erdely.in/mike/arcane-update/internal/version"
)

//go:embed templates/*.html static/*
var assets embed.FS

// Config of the web server.
type Config struct {
	Auth           Auth
	TrustedOrigins []string // extra origins allowed to POST (besides same-origin)
	NewClient      func() *arcane.Client
	Base           engine.Options // timeouts, suffix… (per-run choices are overlaid)
	Store          *Store
	ChooseTimeout  time.Duration // how long a scanned run waits for a choice (default 1h)
	Notify         *notify.Ntfy  // nil = no notifications
	PublicURL      string        // e.g. https://arcane-update.example, for links in notifications
	Schedule       *Schedule     // nil = no scheduled runs
}

// Server is the web UI.
type Server struct {
	cfg  Config
	tmpl *template.Template

	mu      sync.Mutex
	runs    []*Run // newest first
	active  *Run   // the run that isn't over yet, if any
	nextRun time.Time
	wg      sync.WaitGroup
	ctx     context.Context
	stop    context.CancelFunc
}

// New loads the run history and parses the templates.
func New(cfg Config) (*Server, error) {
	if cfg.ChooseTimeout <= 0 {
		cfg.ChooseTimeout = time.Hour
	}
	t, err := template.New("").Funcs(funcs).ParseFS(assets, "templates/*.html")
	if err != nil {
		return nil, err
	}
	s := &Server{cfg: cfg, tmpl: t}
	s.ctx, s.stop = context.WithCancel(context.Background())
	if cfg.Store != nil {
		if s.runs, err = cfg.Store.Load(); err != nil {
			return nil, err
		}
	}
	return s, nil
}

// Handler is the whole site: /healthz is open, everything else needs forward-auth.
func (s *Server) Handler() (http.Handler, error) {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", s.index)
	mux.HandleFunc("POST /runs", s.start)
	mux.HandleFunc("GET /runs/{id}", s.page)
	mux.HandleFunc("GET /runs/{id}/json", s.json)
	mux.HandleFunc("GET /runs/{id}/events", s.events)
	mux.HandleFunc("POST /runs/{id}/apply", s.apply)
	mux.HandleFunc("POST /runs/{id}/answer", s.answer)
	mux.HandleFunc("POST /runs/{id}/cancel", s.cancel)
	static, _ := fs.Sub(assets, "static")
	mux.Handle("GET /static/", http.StripPrefix("/static/", http.FileServerFS(static)))
	mux.HandleFunc("GET /favicon.ico", func(w http.ResponseWriter, r *http.Request) {
		http.ServeFileFS(w, r, static, "favicon.ico") // browsers ask for it at the root
	})

	cop := http.NewCrossOriginProtection()
	for _, o := range s.cfg.TrustedOrigins {
		if err := cop.AddTrustedOrigin(o); err != nil {
			return nil, err
		}
	}
	protected := s.cfg.Auth.Wrap(cop.Handler(secureHeaders(mux)))

	root := http.NewServeMux()
	root.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { fmt.Fprintln(w, "ok") })
	root.Handle("/", protected)
	return root, nil
}

func secureHeaders(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hd := w.Header()
		hd.Set("Content-Security-Policy", "default-src 'self'; frame-ancestors 'none'; base-uri 'none'; form-action 'self'")
		hd.Set("X-Content-Type-Options", "nosniff")
		hd.Set("Referrer-Policy", "same-origin")
		h.ServeHTTP(w, r)
	})
}

// Serve listens on addr until ctx is cancelled, then cancels any run and waits for it.
func (s *Server) Serve(ctx context.Context, addr string) error {
	h, err := s.Handler()
	if err != nil {
		return err
	}
	srv := &http.Server{Addr: addr, Handler: h, ReadHeaderTimeout: 10 * time.Second,
		BaseContext: func(net.Listener) context.Context { return s.ctx }}
	srv.RegisterOnShutdown(s.stop) // ends event streams and the active run
	if s.cfg.Schedule != nil {
		go s.scheduler()
	}
	errc := make(chan error, 1)
	go func() { errc <- srv.ListenAndServe() }()
	slog.Info("listening", "addr", addr)
	select {
	case err := <-errc:
		s.stop()
		return err
	case <-ctx.Done():
	}
	sctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	err = srv.Shutdown(sctx)
	s.Wait(60 * time.Second)
	return err
}

// Wait waits (up to d) for runs to wrap up after the server's context ends.
func (s *Server) Wait(d time.Duration) {
	s.stop()
	done := make(chan struct{})
	go func() { s.wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(d):
		slog.Warn("a run did not stop in time")
	}
}

func (s *Server) find(id string) *Run {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, r := range s.runs {
		if r.ID == id {
			return r
		}
	}
	return nil
}

func (s *Server) persist(r *Run) {
	if s.cfg.Store == nil {
		return
	}
	if err := s.cfg.Store.Save(r); err != nil {
		slog.Error("saving run", "run", r.ID, "err", err)
	}
}

// pages

type indexData struct {
	User     User
	Active   *Run
	Runs     []*Run
	Agents   []arcane.Agent
	AgentErr string
	Prefs    Prefs
	Sev      []string
	Schedule *Schedule
	NextRun  time.Time
	Notify   string
}

var severities = []string{"critical", "high", "medium", "low", "unknown"}

func (s *Server) index(w http.ResponseWriter, r *http.Request) {
	d := indexData{User: userOf(r), Prefs: readPrefs(r, defaultPrefs(s.cfg.Base)), Sev: severities, Schedule: s.cfg.Schedule}
	if s.cfg.Notify != nil {
		d.Notify = s.cfg.Notify.String() + " (" + string(s.cfg.Notify.When) + ")"
	}
	s.mu.Lock()
	d.NextRun = s.nextRun
	if s.active != nil {
		d.Active = s.active.snapshot()
	}
	for _, run := range s.runs[:min(len(s.runs), 50)] {
		d.Runs = append(d.Runs, run.snapshot())
	}
	s.mu.Unlock()
	if d.Active == nil {
		ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
		defer cancel()
		e := engine.New(s.cfg.NewClient(), s.cfg.Base, nil)
		agents, err := e.AgentList(ctx)
		if err != nil {
			d.AgentErr = err.Error()
		}
		d.Agents = agents
	}
	s.render(w, "index.html", d)
}

func (s *Server) render(w http.ResponseWriter, name string, data any) {
	var b bytes.Buffer
	if err := s.tmpl.ExecuteTemplate(&b, name, data); err != nil {
		slog.Error("render", "template", name, "err", err)
		http.Error(w, "internal error rendering the page", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = w.Write(b.Bytes())
}

func (s *Server) fail(w http.ResponseWriter, r *http.Request, code int, msg string) {
	w.WriteHeader(code)
	s.render(w, "error.html", map[string]any{"User": userOf(r), "Code": code, "Msg": msg})
}

type runData struct {
	User   User
	Run    *Run
	Counts map[engine.Status]int
	Sorted []engine.Result
	Last   int
	Events string // URL of the event stream
}

func (s *Server) page(w http.ResponseWriter, r *http.Request) {
	run := s.find(r.PathValue("id"))
	if run == nil {
		s.fail(w, r, http.StatusNotFound, "no such run")
		return
	}
	snap := run.snapshot()
	s.render(w, "run.html", runData{User: userOf(r), Run: snap, Counts: snap.Counts(), Sorted: sortResults(snap.Results),
		Last: len(snap.Events), Events: "/runs/" + snap.ID + "/events"})
}

func (s *Server) json(w http.ResponseWriter, r *http.Request) {
	run := s.find(r.PathValue("id"))
	if run == nil {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(run.snapshot())
}

// sortResults orders like the CLI summary: warnings, skips, ok, failures; then agent.
func sortResults(res []engine.Result) []engine.Result {
	out := append([]engine.Result(nil), res...)
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Status != out[j].Status {
			return out[i].Status > out[j].Status
		}
		return out[i].Agent < out[j].Agent
	})
	return out
}

// actions

func (s *Server) start(w http.ResponseWriter, r *http.Request) {
	u := userOf(r)
	if err := r.ParseForm(); err != nil {
		s.fail(w, r, http.StatusBadRequest, err.Error())
		return
	}
	opt := RunOptions{Refresh: r.Form.Get("refresh") != "", AutoPatch: r.Form.Get("autopatch") != "",
		Fallback: engine.Fallback(r.Form.Get("fallback")), Yes: r.Form.Get("yes") != ""}
	if !validFallback(opt.Fallback) {
		s.fail(w, r, http.StatusBadRequest, "bad fallback")
		return
	}
	for _, a := range r.Form["agent"] {
		if a = strings.TrimSpace(a); a != "" {
			opt.Agents = append(opt.Agents, a)
		}
	}
	prefs := Prefs{Refresh: opt.Refresh, AutoPatch: opt.AutoPatch, Yes: opt.Yes, Fallback: opt.Fallback}
	for _, a := range r.Form["known"] { // every agent the form listed
		if a = strings.TrimSpace(a); a != "" && !slices.Contains(opt.Agents, a) {
			prefs.Skip = append(prefs.Skip, a)
		}
	}
	var sev []string
	for _, v := range r.Form["severity"] {
		if !slices.Contains(severities, v) {
			s.fail(w, r, http.StatusBadRequest, "bad severity "+strconv.Quote(v))
			return
		}
		sev = append(sev, v)
	}
	if len(sev) == 0 && opt.AutoPatch {
		s.fail(w, r, http.StatusBadRequest, "pick at least one severity to patch for, or turn auto-patch off")
		return
	}
	if len(sev) < len(severities) {
		opt.Severity = strings.Join(sev, ",")
	}
	prefs.Severity = sev
	if opt.Yes && opt.Fallback == engine.FallbackAsk {
		opt.Fallback = engine.FallbackAlways // like the CLI's --yes: nobody is there to ask
	}
	writePrefs(w, r, prefs) // even when busy: the form keeps what was just picked

	run, busy := s.begin(u.Name, opt, "")
	if busy != nil {
		w.WriteHeader(http.StatusConflict)
		s.render(w, "error.html", map[string]any{"User": u, "Code": http.StatusConflict,
			"Msg": "Another run is in progress.", "Link": "/runs/" + busy.ID})
		return
	}
	http.Redirect(w, r, "/runs/"+run.ID, http.StatusSeeOther)
}

// begin starts a run unless one is already going (then it returns that one as busy).
func (s *Server) begin(user string, opt RunOptions, trigger string) (run, busy *Run) {
	s.mu.Lock()
	if s.active != nil {
		defer s.mu.Unlock()
		return nil, s.active
	}
	run = newRun(user, opt, time.Now())
	run.Trigger = trigger
	run.persist = s.persist
	ctx, cancel := context.WithCancel(s.ctx)
	run.cancel = cancel
	s.active = run
	s.runs = append([]*Run{run}, s.runs...)
	s.wg.Add(1)
	s.mu.Unlock()

	slog.Info("run started", "run", run.ID, "user", user, "trigger", cmpOr(trigger, "manual"), "agents", opt.Agents)
	go s.execute(ctx, run)
	return run, nil
}

// execute is a run's life: discover, wait for a choice, apply.
func (s *Server) execute(ctx context.Context, run *Run) {
	defer s.wg.Done()
	defer func() {
		run.cancel()
		s.mu.Lock()
		if s.active == run {
			s.active = nil
		}
		s.mu.Unlock()
		s.notifyRun(run, false)
		close(run.done)
	}()
	run.save()
	scheduled := run.Trigger == TriggerSchedule

	opt := s.cfg.Base
	ro := run.Options
	opt.Agents, opt.Refresh, opt.AutoPatch, opt.Severity, opt.Fallback = ro.Agents, ro.Refresh, ro.AutoPatch, ro.Severity, ro.Fallback
	eng := engine.New(s.cfg.NewClient(), opt, run)

	run.Info("arcane-update " + version.String())
	agents, err := eng.AgentList(ctx)
	if err == nil && len(agents) == 0 {
		err = errors.New("no matching agents")
	}
	if err != nil {
		run.emit(Event{Kind: "error", Text: err.Error()})
		run.setPhase(Failed, err.Error())
		return
	}
	var names []string
	for _, a := range agents {
		names = append(names, a.Name)
	}
	run.mu.Lock()
	run.Agents = names
	run.mu.Unlock()
	run.Info("agents: " + strings.Join(names, " "))

	cands := eng.Discover(ctx, agents)
	if ctx.Err() != nil {
		run.setPhase(Cancelled, "cancelled while looking for updates")
		return
	}
	run.mu.Lock()
	run.Candidates = cands
	run.mu.Unlock()
	if len(cands) == 0 {
		run.setPhase(Done, fmt.Sprintf("everything is up to date across %d agent(s)", len(agents)))
		return
	}
	wait := s.cfg.ChooseTimeout
	var ch choice
	if auto := scheduled && s.cfg.Schedule.Mode == ModeApply; auto || ro.Yes {
		if auto {
			run.Info(fmt.Sprintf("found %d update(s); the schedule applies them all", len(cands)))
			ch = choice{user: TriggerSchedule}
		} else {
			run.Info(fmt.Sprintf("found %d update(s); applying them all without asking", len(cands)))
			ch = choice{user: run.User}
		}
		for i := range cands {
			ch.apply = append(ch.apply, i)
		}
	} else {
		if scheduled {
			wait = s.cfg.Schedule.Wait
		}
		run.Info(fmt.Sprintf("found %d update(s); choose which to apply", len(cands)))
		run.setPhase(Choosing, "")
		if scheduled {
			s.notifyRun(run, true)
		}
		timer := time.NewTimer(wait)
		defer timer.Stop()
		select {
		case ch = <-run.choice:
		case <-timer.C:
			for _, c := range cands {
				eng.Skip(c, "not applied (nobody chose within "+wait.String()+")")
			}
			run.setPhase(Done, "nothing applied: no choice was made in time")
			return
		case <-ctx.Done():
			run.setPhase(Cancelled, "cancelled before applying")
			return
		}
	}

	chosen := map[int]bool{}
	for _, i := range ch.apply {
		chosen[i] = true
	}
	var todo []engine.Candidate
	for i, c := range cands {
		if chosen[i] {
			todo = append(todo, c)
		} else {
			eng.Skip(c, "ignored by "+ch.user)
		}
	}
	if len(todo) == 0 {
		run.setPhase(Done, "nothing applied (plan only)")
		return
	}
	run.mu.Lock()
	run.AppliedBy = ch.user
	run.mu.Unlock()
	slog.Info("applying", "run", run.ID, "user", ch.user, "items", len(todo))
	run.Info(fmt.Sprintf("%s is applying %d update(s)", ch.user, len(todo)))
	run.setPhase(Applying, "")
	eng.Apply(ctx, todo)
	if ctx.Err() != nil {
		run.setPhase(Cancelled, "cancelled while applying; see the results for what was done")
		return
	}
	run.setPhase(Done, "")
	slog.Info("run done", "run", run.ID, "counts", run.snapshot().Counts())
}

func (s *Server) apply(w http.ResponseWriter, r *http.Request) {
	run := s.find(r.PathValue("id"))
	if run == nil {
		s.fail(w, r, http.StatusNotFound, "no such run")
		return
	}
	if err := r.ParseForm(); err != nil {
		s.fail(w, r, http.StatusBadRequest, err.Error())
		return
	}
	var pick []int
	if r.Form.Get("action") == "apply" {
		n := len(run.snapshot().Candidates)
		for _, v := range r.Form["c"] {
			i, err := strconv.Atoi(v)
			if err != nil || i < 0 || i >= n {
				s.fail(w, r, http.StatusBadRequest, "bad selection "+strconv.Quote(v))
				return
			}
			pick = append(pick, i)
		}
	}
	if err := run.Choose(userOf(r).Name, pick); err != nil {
		s.fail(w, r, http.StatusConflict, err.Error())
		return
	}
	http.Redirect(w, r, "/runs/"+run.ID, http.StatusSeeOther)
}

func (s *Server) answer(w http.ResponseWriter, r *http.Request) {
	run := s.find(r.PathValue("id"))
	if run == nil {
		s.fail(w, r, http.StatusNotFound, "no such run")
		return
	}
	yes := r.FormValue("answer") == "yes"
	if err := run.Answer(yes); err != nil {
		s.fail(w, r, http.StatusConflict, err.Error())
		return
	}
	slog.Info("answered", "run", run.ID, "user", userOf(r).Name, "yes", yes)
	http.Redirect(w, r, "/runs/"+run.ID, http.StatusSeeOther)
}

func (s *Server) cancel(w http.ResponseWriter, r *http.Request) {
	run := s.find(r.PathValue("id"))
	if run == nil {
		s.fail(w, r, http.StatusNotFound, "no such run")
		return
	}
	if !run.snapshot().Phase.Final() {
		slog.Info("cancelling", "run", run.ID, "user", userOf(r).Name)
		run.emit(Event{Kind: "warn", Text: "cancelled by " + userOf(r).Name})
		run.Cancel()
	}
	http.Redirect(w, r, "/runs/"+run.ID, http.StatusSeeOther)
}

// events streams a run's log as server-sent events, starting after ?after=N (or
// Last-Event-ID), until the run is over.
func (s *Server) events(w http.ResponseWriter, r *http.Request) {
	run := s.find(r.PathValue("id"))
	if run == nil {
		http.NotFound(w, r)
		return
	}
	after, _ := strconv.Atoi(r.URL.Query().Get("after"))
	if id := r.Header.Get("Last-Event-ID"); id != "" {
		after, _ = strconv.Atoi(id)
	}
	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-cache")
	h.Set("X-Accel-Buffering", "no")
	rc := http.NewResponseController(w)
	ch, unsub := run.subscribe()
	defer unsub()
	ping := time.NewTicker(20 * time.Second)
	defer ping.Stop()
	for {
		evs, ph := run.since(after)
		for _, e := range evs {
			b, _ := json.Marshal(e)
			fmt.Fprintf(w, "id: %d\ndata: %s\n\n", e.Seq, b)
			after = e.Seq
		}
		if ph.Final() {
			fmt.Fprint(w, "event: end\ndata: {}\n\n")
			_ = rc.Flush()
			return
		}
		if err := rc.Flush(); err != nil {
			return
		}
		select {
		case <-ch:
		case <-ping.C:
			fmt.Fprint(w, ": ping\n\n")
		case <-r.Context().Done():
			return
		case <-s.ctx.Done():
			return
		}
	}
}

var funcs = template.FuncMap{
	"version": version.String,
	"icon": func(st engine.Status) string {
		return map[engine.Status]string{engine.OK: "✔", engine.Skip: "⏭", engine.Warn: "!", engine.Fail: "✗"}[st]
	},
	"when": func(t time.Time) string {
		if t.IsZero() {
			return ""
		}
		return t.Local().Format("2006-01-02 15:04:05")
	},
	"took": func(a, b time.Time) string {
		if a.IsZero() || b.IsZero() {
			return ""
		}
		return b.Sub(a).Round(time.Second).String()
	},
	"join": strings.Join,
	"inc":  func(i int) int { return i + 1 },
	"cnt":  func(m map[engine.Status]int, st string) int { return m[engine.Status(st)] },
	"conts": func(cs []engine.ContRef) string {
		var n []string
		for _, c := range cs {
			n = append(n, c.Name)
		}
		return strings.Join(n, ", ")
	},
}
