// Package engine finds image updates across Arcane agents and applies them: plain
// updates, Copacetic patching of images with fixable OS vulnerabilities, compose
// retargeting to/from -patched tags, and one verified deploy per changed project.
// It reports through a UI so the same logic serves the CLI and the web UI.
package engine

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"sync"
	"time"

	"src.erdely.in/mike/arcane-update/internal/arcane"
	"src.erdely.in/mike/arcane-update/internal/tags"
)

// Fallback says what to do when patching a -patched image's new upstream fails.
type Fallback string

const (
	FallbackAsk    Fallback = "ask"    // ask the UI
	FallbackAlways Fallback = "always" // switch to the unpatched upstream and deploy
	FallbackNever  Fallback = "never"  // leave it on the old patched image
)

// Options control a run.
type Options struct {
	Agents        []string // names or IDs; empty = all
	Refresh       bool     // re-check registries before reading update info
	AutoPatch     bool     // scan regular images and patch the ones with fixable vulns
	Suffix        string   // patched tag suffix (default "patched")
	Severity      string   // comma list; only these severities trigger a patch
	Fallback      Fallback
	ScanTimeout   time.Duration
	PatchTimeout  time.Duration
	PollInterval  time.Duration
	DeployTimeout time.Duration
}

// DefaultOptions matches the bash script's defaults.
func DefaultOptions() Options {
	return Options{
		Refresh: true, AutoPatch: true, Suffix: "patched", Fallback: FallbackAsk,
		ScanTimeout: 30 * time.Minute, PatchTimeout: 45 * time.Minute, PollInterval: 5 * time.Second,
		DeployTimeout: 30 * time.Minute,
	}
}

// Kind of a candidate.
type Kind string

const (
	Regular Kind = "regular" // an image with an update
	Patched Kind = "patched" // a -patched image whose upstream may have moved on
)

// ContRef is a container that uses a candidate's image.
type ContRef struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	ProjectID string `json:"projectId,omitempty"` // "" = standalone
	Service   string `json:"service,omitempty"`
}

// Candidate is one image on one agent that discovery thinks needs work.
type Candidate struct {
	AgentID    string    `json:"agentId"`
	AgentName  string    `json:"agentName"`
	Kind       Kind      `json:"kind"`
	Image      string    `json:"image"`
	Upstream   string    `json:"upstream,omitempty"` // for Patched: the upstream to patch (the new tag's, when NewTag is set)
	NewTag     string    `json:"newTag,omitempty"`   // a newer version tag the service follows (updater.strategy: tag)
	Info       string    `json:"info"`               // e.g. "2.38.0 → 2.39.0"
	Containers []ContRef `json:"containers"`
}

// Status of a result line.
type Status string

const (
	OK   Status = "ok"
	Warn Status = "warn"
	Skip Status = "skip"
	Fail Status = "fail"
)

// Result is one line of the run log.
type Result struct {
	Status Status `json:"status"`
	Agent  string `json:"agent"`
	Target string `json:"target"`
	Detail string `json:"detail"`
}

// UI is how the engine talks to its user.
type UI interface {
	Info(msg string)
	Warn(msg string)
	// Step runs fn while showing title (a spinner in a terminal).
	Step(ctx context.Context, title string, fn func(context.Context) error) error
	// Confirm asks a yes/no question; only called when Options.Fallback is FallbackAsk.
	Confirm(ctx context.Context, question string) bool
	// Record is called for every result as it happens.
	Record(Result)
}

// Engine runs discovery and updates against one Arcane server.
type Engine struct {
	C   *arcane.Client
	Opt Options
	UI  UI
	// Tags lists a repository's tags, for -patched services that follow version tags
	// (Arcane only checks their local -patched tag). Default: the image's registry.
	Tags tags.Lister

	mu       sync.Mutex
	results  []Result
	patchAPI bool
	projects map[string][]arcane.Project // per agent
	queue    deployQueue
	imgSnap  map[string][]arcane.Image // per agent, during discovery
}

// New returns an engine. Zero option values fall back to the defaults.
func New(c *arcane.Client, opt Options, ui UI) *Engine {
	d := DefaultOptions()
	if opt.Suffix == "" {
		opt.Suffix = d.Suffix
	}
	if opt.Fallback == "" {
		opt.Fallback = d.Fallback
	}
	for _, p := range []struct{ v, def *time.Duration }{
		{&opt.ScanTimeout, &d.ScanTimeout}, {&opt.PatchTimeout, &d.PatchTimeout},
		{&opt.PollInterval, &d.PollInterval}, {&opt.DeployTimeout, &d.DeployTimeout},
	} {
		if *p.v <= 0 {
			*p.v = *p.def
		}
	}
	return &Engine{C: c, Opt: opt, UI: ui, Tags: tags.Registry{}.List, projects: map[string][]arcane.Project{},
		imgSnap: map[string][]arcane.Image{}}
}

// Results returns every result recorded so far.
func (e *Engine) Results() []Result {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]Result(nil), e.results...)
}

// PatchAPI reports whether the server's image-patch API was found (set by Discover).
func (e *Engine) PatchAPI() bool { return e.patchAPI }

func (e *Engine) record(st Status, agent, target, detail string) {
	r := Result{Status: st, Agent: agent, Target: target, Detail: detail}
	e.mu.Lock()
	e.results = append(e.results, r)
	e.mu.Unlock()
	e.UI.Record(r)
}

func (e *Engine) info(format string, a ...any) { e.UI.Info(fmt.Sprintf(format, a...)) }
func (e *Engine) warn(format string, a ...any) { e.UI.Warn(fmt.Sprintf(format, a...)) }

var arcaneSelf = regexp.MustCompile(`getarcaneapp/(manager|arcane)|ofkm/arcane`)

// IsArcane reports whether ref is Arcane's own image (updated last, never patched).
func IsArcane(ref string) bool { return arcaneSelf.MatchString(ref) }

func cut(s string, n int) string {
	s = strings.TrimSpace(s)
	if r := []rune(s); len(r) > n {
		return string(r[:n])
	}
	return s
}

func errText(err error, n int) string {
	if err == nil {
		return ""
	}
	return cut(lastLine(err.Error()), n)
}

func lastLine(s string) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		if l := strings.TrimSpace(lines[i]); l != "" {
			return l
		}
	}
	return ""
}

func (e *Engine) sevNote() string {
	if e.Opt.Severity == "" {
		return ""
	}
	return " (" + e.Opt.Severity + ")"
}
