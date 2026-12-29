package web

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"sync"
	"time"

	"src.erdely.in/mike/arcane-update/internal/engine"
)

// Phase of a run.
type Phase string

const (
	Discovering Phase = "discovering" // finding updates
	Choosing    Phase = "choosing"    // waiting for the user to pick what to apply
	Applying    Phase = "applying"
	Done        Phase = "done"
	Cancelled   Phase = "cancelled"
	Failed      Phase = "failed" // couldn't get started (e.g. Arcane unreachable)
)

// Final says whether the run is over.
func (p Phase) Final() bool { return p == Done || p == Cancelled || p == Failed }

// Event is one line of a run's live log.
type Event struct {
	Seq    int            `json:"seq"`
	Time   time.Time      `json:"time"`
	Kind   string         `json:"kind"` // info warn error step stepdone stepfail result ask phase
	Text   string         `json:"text"`
	Ref    int            `json:"ref,omitempty"` // stepdone/stepfail: Seq of the step
	Result *engine.Result `json:"result,omitempty"`
}

// RunOptions are what the user chose when starting a run.
type RunOptions struct {
	Agents    []string        `json:"agents,omitempty"`
	Refresh   bool            `json:"refresh"`
	AutoPatch bool            `json:"autoPatch"`
	Severity  string          `json:"severity,omitempty"`
	Fallback  engine.Fallback `json:"fallback"`
	Yes       bool            `json:"yes,omitempty"` // apply everything found without asking (the CLI's --yes)
}

// Run is one scan (and maybe apply) started from the web UI. It is the engine's UI:
// what the engine reports becomes events streamed to browsers.
type Run struct {
	mu sync.Mutex

	ID         string             `json:"id"`
	User       string             `json:"user"`
	Trigger    string             `json:"trigger,omitempty"` // "" (someone started it) or "schedule"
	Started    time.Time          `json:"started"`
	Finished   time.Time          `json:"finished,omitzero"`
	Options    RunOptions         `json:"options"`
	Phase      Phase              `json:"phase"`
	Note       string             `json:"note,omitempty"` // how it ended, if not plainly
	Agents     []string           `json:"agentNames,omitempty"`
	Candidates []engine.Candidate `json:"candidates,omitempty"`
	AppliedBy  string             `json:"appliedBy,omitempty"`
	Results    []engine.Result    `json:"results,omitempty"`
	Events     []Event            `json:"events"`
	Question   string             `json:"question,omitempty"` // pending Confirm

	subs    map[chan struct{}]struct{}
	cancel  context.CancelFunc
	choice  chan choice
	answer  chan bool
	done    chan struct{}
	persist func(*Run) // saves the run (called without mu held)
	told    bool       // a "waiting for your choice" notification went out
}

// choice is what the user picked in the Choosing phase.
type choice struct {
	user  string
	apply []int // candidate indexes; nil = finish without applying
}

func newRunID(now time.Time) string {
	b := make([]byte, 3)
	_, _ = rand.Read(b)
	return now.Format("20060102-150405") + "-" + hex.EncodeToString(b)
}

func newRun(user string, opt RunOptions, now time.Time) *Run {
	return &Run{ID: newRunID(now), User: user, Started: now, Options: opt, Phase: Discovering,
		subs: map[chan struct{}]struct{}{}, choice: make(chan choice, 1), answer: make(chan bool, 1),
		done: make(chan struct{})}
}

// emit appends an event and wakes the streams. Callers hold no lock.
func (r *Run) emit(e Event) int {
	r.mu.Lock()
	e.Seq = len(r.Events) + 1
	if e.Time.IsZero() {
		e.Time = time.Now()
	}
	r.Events = append(r.Events, e)
	for ch := range r.subs {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
	r.mu.Unlock()
	return e.Seq
}

func (r *Run) setPhase(p Phase, note string) {
	r.mu.Lock()
	r.Phase = p
	if note != "" {
		r.Note = note
	}
	if p.Final() {
		r.Finished = time.Now()
		r.Question = ""
	}
	r.mu.Unlock()
	r.emit(Event{Kind: "phase", Text: string(p)})
	r.save()
}

func (r *Run) save() {
	if r.persist != nil {
		r.persist(r)
	}
}

// subscribe returns a channel that is signalled when events arrive.
func (r *Run) subscribe() (chan struct{}, func()) {
	ch := make(chan struct{}, 1)
	r.mu.Lock()
	r.subs[ch] = struct{}{}
	r.mu.Unlock()
	return ch, func() {
		r.mu.Lock()
		delete(r.subs, ch)
		r.mu.Unlock()
	}
}

// since returns the events after seq and the current phase.
func (r *Run) since(seq int) ([]Event, Phase) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if seq < 0 || seq > len(r.Events) {
		seq = len(r.Events)
	}
	return append([]Event(nil), r.Events[seq:]...), r.Phase
}

// snapshot is a copy that is safe to read (render, marshal) without the lock.
func (r *Run) snapshot() *Run {
	r.mu.Lock()
	defer r.mu.Unlock()
	return &Run{ID: r.ID, User: r.User, Trigger: r.Trigger, Started: r.Started, Finished: r.Finished, Options: r.Options,
		Phase: r.Phase, Note: r.Note, Agents: r.Agents, AppliedBy: r.AppliedBy,
		Candidates: append([]engine.Candidate(nil), r.Candidates...),
		Results:    append([]engine.Result(nil), r.Results...),
		Events:     append([]Event(nil), r.Events...), Question: r.Question}
}

// Cancel stops the run (engine work in flight finishes its current call).
func (r *Run) Cancel() {
	r.mu.Lock()
	c := r.cancel
	r.mu.Unlock()
	if c != nil {
		c()
	}
}

// Choose hands the user's pick to a run waiting in the Choosing phase.
func (r *Run) Choose(user string, apply []int) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.Phase != Choosing {
		return fmt.Errorf("run is %s, not waiting for a choice", r.Phase)
	}
	select {
	case r.choice <- choice{user: user, apply: apply}:
		r.Phase = Applying // so a page rendered right after doesn't offer the choice again
		return nil
	default:
		return fmt.Errorf("a choice was already made")
	}
}

// Answer replies to the pending question.
func (r *Run) Answer(yes bool) error {
	r.mu.Lock()
	q := r.Question
	r.mu.Unlock()
	if q == "" {
		return fmt.Errorf("no question is waiting")
	}
	select {
	case r.answer <- yes:
		r.mu.Lock()
		r.Question = ""
		r.mu.Unlock()
		return nil
	default:
		return fmt.Errorf("already answered")
	}
}

// engine.UI

func (r *Run) Info(msg string) { r.emit(Event{Kind: "info", Text: msg}) }
func (r *Run) Warn(msg string) { r.emit(Event{Kind: "warn", Text: msg}) }

func (r *Run) Step(ctx context.Context, title string, fn func(context.Context) error) error {
	seq := r.emit(Event{Kind: "step", Text: title})
	start := time.Now()
	err := fn(ctx)
	d := time.Since(start).Round(100 * time.Millisecond)
	if err != nil {
		r.emit(Event{Kind: "stepfail", Ref: seq, Text: fmt.Sprintf("%s failed after %s", title, d)})
	} else {
		r.emit(Event{Kind: "stepdone", Ref: seq, Text: fmt.Sprintf("%s (%s)", title, d)})
	}
	return err
}

func (r *Run) Confirm(ctx context.Context, q string) bool {
	r.mu.Lock()
	r.Question = q
	r.mu.Unlock()
	r.emit(Event{Kind: "ask", Text: q})
	r.save()
	var yes bool
	select {
	case yes = <-r.answer:
	case <-ctx.Done():
	}
	r.mu.Lock()
	r.Question = ""
	r.mu.Unlock()
	r.emit(Event{Kind: "info", Text: map[bool]string{true: "→ yes", false: "→ no"}[yes]})
	return yes
}

func (r *Run) Record(res engine.Result) {
	r.mu.Lock()
	r.Results = append(r.Results, res)
	r.mu.Unlock()
	r.emit(Event{Kind: "result", Result: &res, Text: res.Target + ": " + res.Detail})
}

// Counts of results by status.
func (r *Run) Counts() map[engine.Status]int {
	n := map[engine.Status]int{}
	for _, res := range r.Results {
		n[res.Status]++
	}
	return n
}
