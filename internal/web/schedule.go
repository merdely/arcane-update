package web

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"src.erdely.in/mike/arcane-update/internal/engine"
	"src.erdely.in/mike/arcane-update/internal/notify"
)

// TriggerSchedule marks runs the schedule started (and is the "user" who applies them
// in apply mode).
const TriggerSchedule = "schedule"

// Schedule modes.
const (
	ModePlan  = "plan"  // find updates, notify, and wait for someone to choose
	ModeApply = "apply" // find updates and apply all of them (like the CLI's -y)
)

// Schedule starts runs on a cron schedule.
type Schedule struct {
	Cron    *Cron
	Mode    string
	Options RunOptions
	Wait    time.Duration // plan mode: how long the found updates wait for a choice
}

// scheduler starts a run at every scheduled time until the server stops.
func (s *Server) scheduler() {
	sc := s.cfg.Schedule
	for {
		next := sc.Cron.Next(time.Now())
		s.mu.Lock()
		s.nextRun = next
		s.mu.Unlock()
		if next.IsZero() {
			slog.Warn("the schedule never fires", "schedule", sc.Cron.String())
			return
		}
		slog.Info("next scheduled run", "at", next.Format(time.RFC3339), "mode", sc.Mode)
		t := time.NewTimer(time.Until(next))
		select {
		case <-s.ctx.Done():
			t.Stop()
			return
		case <-t.C:
		}
		s.runScheduled()
	}
}

func (s *Server) runScheduled() {
	if _, busy := s.begin(TriggerSchedule, s.cfg.Schedule.Options, TriggerSchedule); busy != nil {
		slog.Warn("skipping the scheduled run: another run is in progress", "run", busy.ID)
		s.send(notify.Report{Headline: "scheduled run skipped", Error: fmt.Sprintf("scheduled run skipped: run %s (%s) was still in progress",
			busy.ID, busy.snapshot().Phase), Click: s.link(busy.ID)}, true)
	}
}

func (s *Server) link(id string) string {
	if s.cfg.PublicURL == "" {
		return ""
	}
	return strings.TrimSuffix(s.cfg.PublicURL, "/") + "/runs/" + id
}

// notifyRun reports a run: when it's over, or (waiting) when a scheduled plan is
// waiting for a choice.
func (s *Server) notifyRun(run *Run, waiting bool) {
	if s.cfg.Notify == nil {
		return
	}
	snap := run.snapshot()
	r := notify.Report{Found: snap.Candidates, Results: snap.Results, Applied: snap.AppliedBy != "",
		Unattended: snap.Trigger == TriggerSchedule, Cancelled: snap.Phase == Cancelled, Waiting: waiting,
		Click: s.link(snap.ID)}
	if snap.Phase == Failed {
		r.Error = snap.Note
	}
	run.mu.Lock()
	told := run.told
	if waiting {
		run.told = true
	}
	run.mu.Unlock()
	// the "waiting" message already said what was found; don't repeat it when nothing came of it
	if !waiting && told && !r.Applied && countOf(r.Results, engine.Warn)+countOf(r.Results, engine.Fail) == 0 && r.Error == "" {
		return
	}
	s.send(r, false)
}

func countOf(res []engine.Result, st engine.Status) int {
	n := 0
	for _, r := range res {
		if r.Status == st {
			n++
		}
	}
	return n
}

// send delivers a report if the notification policy wants it (or force).
func (s *Server) send(r notify.Report, force bool) {
	n := s.cfg.Notify
	if n == nil || !(force || r.Waiting || n.Wants(r)) {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if err := n.Send(ctx, notify.Build(r)); err != nil {
		slog.Warn("notification failed", "to", n.String(), "err", err)
	}
}
