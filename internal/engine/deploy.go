package engine

import (
	"context"
	"fmt"
	"strings"

	"src.erdely.in/mike/arcane-update/internal/arcane"
)

// Compose edits and rebuilt -patched images don't deploy right away: each one is queued
// for its project, and every queued project is deployed once at the end of a pass,
// however many of its images changed. Afterwards the running containers decide what
// worked: Arcane can report a failed deploy although every service was recreated (e.g.
// a one-shot helper that exits 0), and can report success while compose kept an old
// container.

type deployItem struct {
	agentName, project, image string
	want                      string // image ID the item's containers must run ("" = don't check)
	conts                     []ContRef
	okStatus                  Status
	okDetail, failPrefix      string
}

type deployJob struct {
	eid, pid string
	action   string // up (recreate what changed, no pull) or redeploy (pull + recreate)
	items    []deployItem
}

type deployQueue struct {
	jobs []*deployJob
}

func (q *deployQueue) add(eid, pid, action string, it deployItem) {
	for _, j := range q.jobs {
		if j.eid == eid && j.pid == pid {
			if action == "redeploy" {
				j.action = "redeploy"
			}
			j.items = append(j.items, it)
			return
		}
	}
	q.jobs = append(q.jobs, &deployJob{eid: eid, pid: pid, action: action, items: []deployItem{it}})
}

func (e *Engine) queueDeploy(eid, pid, action string, it deployItem) {
	e.queue.add(eid, pid, action, it)
	e.info("[%s] %s: deploy queued (%s)", it.agentName, it.project, it.image)
}

// flushDeploys deploys every queued project once and records each item's outcome.
func (e *Engine) flushDeploys(ctx context.Context) {
	jobs := e.queue.jobs
	e.queue.jobs = nil
	for _, j := range jobs {
		if ctx.Err() != nil {
			for _, it := range j.items {
				e.record(Warn, it.agentName, it.image, it.failPrefix+"not deployed: run cancelled (deploy "+it.project+" by hand)")
			}
			continue
		}
		e.runDeploy(ctx, j)
	}
}

func (e *Engine) runDeploy(ctx context.Context, j *deployJob) {
	en, p := j.items[0].agentName, j.items[0].project
	a1, a2 := j.action, "redeploy"
	if a1 == "redeploy" {
		a2 = "up"
	}
	var derr error
	deploy := func(action string) error {
		dctx, cancel := context.WithTimeout(ctx, e.Opt.DeployTimeout)
		defer cancel()
		return e.C.Deploy(dctx, j.eid, j.pid, action, nil)
	}
	if err := e.UI.Step(ctx, fmt.Sprintf("[%s] %s: %s (%d image(s))…", en, p, a1, len(j.items)), func(context.Context) error {
		return deploy(a1)
	}); err != nil {
		derr = err
		// redeploy also pulls; a local-only -patched tag can make that fail, so try the other action
		if e.UI.Step(ctx, fmt.Sprintf("[%s] %s: %s failed, trying %s…", en, p, a1, a2), func(context.Context) error {
			return deploy(a2)
		}) == nil {
			derr = nil
		}
	}

	stale := make([][]string, len(j.items))
	check := func() bool {
		cl, _ := e.C.Containers(ctx, j.eid, false)
		found := false
		for i, it := range j.items {
			stale[i] = staleIn(cl, it.conts, it.want)
			found = found || len(stale[i]) > 0
		}
		return found
	}
	if check() {
		var names []string
		for _, s := range stale {
			names = append(names, s...)
		}
		e.warn("[%s] %s: %s still on the old image after deploy; force-recreating", en, p, strings.Join(names, " "))
		_ = e.UI.Step(ctx, fmt.Sprintf("[%s] %s: force-recreating…", en, p), func(ctx context.Context) error {
			return e.C.Deploy(ctx, j.eid, j.pid, "up", &arcane.DeployOptions{ForceRecreate: true, PullPolicy: "never"})
		})
		check()
	}

	cl, _ := e.C.Containers(ctx, j.eid, false)
	es := errText(derr, 160)
	anyOK := false
	for i, it := range j.items {
		if len(stale[i]) > 0 {
			d := it.failPrefix
			if es != "" {
				d += "deploy failed: " + es + "; "
			}
			e.record(Fail, en, it.image, d+"still running the old image: "+strings.Join(stale[i], " "))
			continue
		}
		if es != "" {
			var down []string
			if it.want != "" {
				down = downIn(cl, it.conts)
			}
			if it.want == "" || len(down) > 0 {
				d := it.failPrefix + "deploy failed: " + es
				if len(down) > 0 {
					d += "; not running: " + strings.Join(down, " ")
				}
				e.record(Fail, en, it.image, d)
				continue
			}
		}
		e.record(it.okStatus, en, it.image, it.okDetail)
		anyOK = true
	}
	if anyOK && es != "" {
		e.record(Warn, en, p, fmt.Sprintf("Arcane reported '%s' on deploy, but the updated containers are running their new images", es))
	}
}
