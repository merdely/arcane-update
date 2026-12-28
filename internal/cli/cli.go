// Package cli is arcane-update's command line: the same flags and flow as the bash
// script (find → choose → apply → summary), without arcane-cli, jq, curl or gum.
package cli

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"charm.land/huh/v2"
	"charm.land/lipgloss/v2"

	"src.erdely.in/mike/arcane-update/internal/arcane"
	"src.erdely.in/mike/arcane-update/internal/engine"
	"src.erdely.in/mike/arcane-update/internal/notify"
	"src.erdely.in/mike/arcane-update/internal/version"
)

const usageText = `usage: arcane-update [options]
       arcane-update serve [options]   (web UI; see arcane-update serve --help)

  -n, --dry-run        find updates and show the plan, change nothing
  -y, --yes            no prompts: update everything found, auto-fallback on failed patches
  -a, --agent NAME|ID  only this agent/environment (comma-separate for several)
      --no-refresh     use Arcane's cached update info instead of re-checking registries
      --no-fallback    never rewrite compose files when a patch fails
      --no-auto-patch  don't scan/patch regular images; always re-patch -patched ones
      --patch-severity LIST  only fixable vulns of these severities trigger a patch
                       (comma list of critical,high,medium,low,unknown; default: all)
      --no-notify      don't send the ntfy notification (when ARCANE_UPDATE_NTFY_TOPIC is set)
      --debug DIR      save every raw API response into DIR (for troubleshooting)
      --version        print the version and exit
  -h, --help

Server and key come from ARCANE_URL / ARCANE_API_KEY (or ARCANE_TOKEN; *_FILE reads
the value from a file), else from
arcane-cli's config (~/.config/arcanecli.yml, or ARCANE_CLI_CONFIG).
Other env: ARCANE_AUTH_HEADER, ARCANE_PATCH_SUFFIX, PATCH_SEVERITY,
SCAN_TIMEOUT / PATCH_TIMEOUT / POLL_INTERVAL (seconds).
Notifications: ARCANE_UPDATE_NTFY_TOPIC (a topic, or https://server/topic), _SERVER
(default https://ntfy.sh), _TOKEN / _TOKEN_FILE or _USER / _PASSWORD, and _ON
(changes, the default; problems; always). See arcane-update serve --help.
`

type flags struct {
	dryRun, yes, noRefresh, noFallback, noAutoPatch, noNotify bool
	version                                                   bool
	agents, severity, debugDir                                string
}

func parseFlags(args []string, stderr io.Writer) (flags, error) {
	var f flags
	fs := flag.NewFlagSet("arcane-update", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	for _, n := range []string{"n", "dry-run"} {
		fs.BoolVar(&f.dryRun, n, false, "")
	}
	for _, n := range []string{"y", "yes"} {
		fs.BoolVar(&f.yes, n, false, "")
	}
	for _, n := range []string{"a", "agent", "e", "env"} {
		fs.StringVar(&f.agents, n, "", "")
	}
	fs.BoolVar(&f.noRefresh, "no-refresh", false, "")
	fs.BoolVar(&f.noFallback, "no-fallback", false, "")
	fs.BoolVar(&f.noAutoPatch, "no-auto-patch", false, "")
	fs.BoolVar(&f.noNotify, "no-notify", false, "")
	fs.StringVar(&f.severity, "patch-severity", os.Getenv("PATCH_SEVERITY"), "")
	fs.StringVar(&f.debugDir, "debug", "", "")
	fs.BoolVar(&f.version, "version", false, "")
	help := false
	for _, n := range []string{"h", "help"} {
		fs.BoolVar(&help, n, false, "")
	}
	if err := fs.Parse(args); err != nil {
		fmt.Fprint(stderr, usageText)
		return f, err
	}
	if help {
		fmt.Fprint(os.Stdout, usageText)
		return f, flag.ErrHelp
	}
	if fs.NArg() > 0 {
		fmt.Fprint(stderr, usageText)
		return f, fmt.Errorf("unexpected argument %q", fs.Arg(0))
	}
	return f, nil
}

// Config is how to reach Arcane.
type Config struct {
	URL, APIKey, Token, AuthHeader string
}

var cfgLine = regexp.MustCompile(`(?i)^\s*(server[-_]?url|api[-_]?key)\s*:\s*["']?([^"' #]+)`)

// LoadConfig reads the environment, falling back to arcane-cli's config file.
func LoadConfig() (Config, error) {
	c := Config{URL: os.Getenv("ARCANE_URL"), APIKey: os.Getenv("ARCANE_API_KEY"),
		Token: os.Getenv("ARCANE_TOKEN"), AuthHeader: cmpOr(os.Getenv("ARCANE_AUTH_HEADER"), "X-API-Key")}
	// ARCANE_API_KEY_FILE / ARCANE_TOKEN_FILE: read from a file (Docker secrets)
	for _, f := range []struct {
		env string
		dst *string
	}{{"ARCANE_API_KEY_FILE", &c.APIKey}, {"ARCANE_TOKEN_FILE", &c.Token}} {
		if p := os.Getenv(f.env); p != "" && *f.dst == "" {
			b, err := os.ReadFile(p)
			if err != nil {
				return c, fmt.Errorf("%s: %w", f.env, err)
			}
			*f.dst = strings.TrimSpace(string(b))
		}
	}
	path := os.Getenv("ARCANE_CLI_CONFIG")
	if path == "" {
		if home, err := os.UserHomeDir(); err == nil {
			path = filepath.Join(home, ".config", "arcanecli.yml")
		}
	}
	if f, err := os.Open(path); err == nil {
		defer f.Close()
		sc := bufio.NewScanner(f)
		for sc.Scan() {
			m := cfgLine.FindStringSubmatch(sc.Text())
			if m == nil {
				continue
			}
			k := strings.ToLower(strings.NewReplacer("-", "", "_", "").Replace(m[1]))
			if k == "serverurl" && c.URL == "" {
				c.URL = m[2]
			}
			if k == "apikey" && c.APIKey == "" {
				c.APIKey = m[2]
			}
		}
	}
	c.URL = strings.TrimSuffix(strings.TrimSuffix(c.URL, "/"), "/api")
	if c.URL == "" {
		return c, errors.New("no server URL (set ARCANE_URL or 'arcane-cli config set server-url …')")
	}
	if c.APIKey == "" && c.Token == "" {
		return c, errors.New("no API key (set ARCANE_API_KEY or 'arcane-cli config set api-key …')")
	}
	return c, nil
}

// Client builds an Arcane client from the config.
func (c Config) Client() *arcane.Client {
	cl := arcane.New(c.URL, c.APIKey)
	cl.Token, cl.AuthHeader = c.Token, c.AuthHeader
	return cl
}

func cmpOr(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

func envSeconds(name string, def time.Duration) time.Duration {
	if n, err := strconv.Atoi(os.Getenv(name)); err == nil && n >= 0 {
		return time.Duration(n) * time.Second
	}
	return def
}

// EnvOptions are the engine defaults adjusted by the environment (ARCANE_PATCH_SUFFIX,
// PATCH_SEVERITY, SCAN_TIMEOUT, PATCH_TIMEOUT, POLL_INTERVAL); shared with serve.
func EnvOptions() engine.Options {
	opt := engine.DefaultOptions()
	opt.Suffix = cmpOr(os.Getenv("ARCANE_PATCH_SUFFIX"), "patched")
	opt.Severity = os.Getenv("PATCH_SEVERITY")
	opt.ScanTimeout = envSeconds("SCAN_TIMEOUT", opt.ScanTimeout)
	opt.PatchTimeout = envSeconds("PATCH_TIMEOUT", opt.PatchTimeout)
	opt.PollInterval = envSeconds("POLL_INTERVAL", opt.PollInterval)
	return opt
}

// StateDir is $XDG_STATE_HOME/arcane-update (~/.local/state/arcane-update).
func StateDir() (string, error) {
	dir := os.Getenv("XDG_STATE_HOME")
	if dir == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		dir = filepath.Join(home, ".local", "state")
	}
	return filepath.Join(dir, "arcane-update"), nil
}

// Run is the command line; it returns the exit code (0 ok, 1 error, 2 something
// failed, 130 cancelled).
func Run(args []string) int {
	f, err := parseFlags(args, os.Stderr)
	if errors.Is(err, flag.ErrHelp) {
		return 0
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	if f.version {
		fmt.Println("arcane-update " + version.String())
		return 0
	}
	ui := newTermUI()
	cfg, err := LoadConfig()
	if err != nil {
		ui.Error(err.Error())
		return 1
	}
	c := cfg.Client()
	if f.debugDir != "" {
		if err := os.MkdirAll(f.debugDir, 0o700); err != nil {
			ui.Error(err.Error())
			return 1
		}
		c.DebugDir = f.debugDir
	}

	opt := EnvOptions()
	opt.Refresh = !f.noRefresh
	opt.AutoPatch = !f.noAutoPatch
	opt.Severity = f.severity
	switch {
	case f.noFallback:
		opt.Fallback = engine.FallbackNever
	case f.yes:
		opt.Fallback = engine.FallbackAlways
	}
	for _, a := range strings.Split(f.agents, ",") {
		if a = strings.TrimSpace(a); a != "" {
			opt.Agents = append(opt.Agents, a)
		}
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	var ntfy *notify.Ntfy
	if !f.noNotify {
		if ntfy, err = notify.New(notify.EnvConfig()); err != nil {
			ui.Error(err.Error())
			return 1
		}
	}
	return run(ctx, c, opt, f, ui, ntfy)
}

func run(ctx context.Context, c *arcane.Client, opt engine.Options, f flags, ui *termUI, ntfy *notify.Ntfy) int {
	eng := engine.New(c, opt, ui)
	rep := notify.Report{Unattended: !ui.ask}
	send := func() {
		rep.Results, rep.Cancelled = eng.Results(), ctx.Err() != nil
		if ntfy != nil && ntfy.Wants(rep) {
			nctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			if err := ntfy.Send(nctx, notify.Build(rep)); err != nil {
				ui.Warn("notification failed: " + err.Error())
			}
		}
	}
	done := func() int { // summary, log, notification
		code := finish(eng, ui)
		send()
		return code
	}
	ui.Info("arcane-update " + version.String())
	agents, err := eng.AgentList(ctx)
	if err != nil {
		ui.Error(err.Error())
		rep.Error = err.Error()
		send()
		return 1
	}
	if len(agents) == 0 {
		ui.Error("no matching agents")
		rep.Error = "no matching agents"
		send()
		return 1
	}
	var an []string
	for _, a := range agents {
		an = append(an, a.Name)
	}
	ui.Info("agents: " + strings.Join(an, " "))

	cands := eng.Discover(ctx, agents)
	rep.Found = cands
	if ctx.Err() != nil {
		ui.Warn("cancelled")
		return 130
	}
	if len(cands) == 0 {
		fmt.Println(ui.style(styleOK, fmt.Sprintf("Everything is up to date across %d agent(s).", len(agents))))
		return done()
	}

	labels := make([]string, len(cands))
	for i, cd := range cands {
		labels[i] = strings.ReplaceAll(fmt.Sprintf("%02d │ %-12.12s │ %-7s │ %s  [%s] (%d ctr)",
			i+1, cd.AgentName, cd.Kind, cd.Image, cd.Info, len(cd.Containers)), ",", " ")
	}
	fmt.Println(ui.style(styleBold, fmt.Sprintf("Found %d update(s):", len(cands))))
	for _, l := range labels {
		fmt.Println("  " + l)
	}
	if opt.AutoPatch && eng.PatchAPI() {
		sev := ""
		if opt.Severity != "" {
			sev = " (" + opt.Severity + ")"
		}
		ui.Info(fmt.Sprintf("  each new image is scanned; compose services with fixable OS vulns%s get a Copacetic", sev))
		ui.Info(fmt.Sprintf("  -%s image (compose switched + project redeployed); --no-auto-patch turns this off", opt.Suffix))
	}
	fmt.Println()

	sel := make([]int, len(cands))
	for i := range sel {
		sel[i] = i
	}
	// ask unless -y; a dry run without a terminal just lists everything
	if !f.yes && (ui.ask || !f.dryRun) {
		if !ui.ask {
			ui.Error("not a terminal: use -y to update everything found, or -n for a dry run")
			return 1
		}
		opts := make([]huh.Option[int], len(cands))
		for i, l := range labels {
			opts[i] = huh.NewOption(l, i).Selected(true)
		}
		if err := huh.NewForm(huh.NewGroup(huh.NewMultiSelect[int]().
			Title("Space = toggle (unchecked = ignore this run), Enter = continue").
			Options(opts...).Height(min(len(cands)+2, 30)).Value(&sel))).
			WithOutput(os.Stderr).RunWithContext(ctx); err != nil {
			ui.Warn("cancelled")
			return 130
		}
	}
	chosen := map[int]bool{}
	for _, i := range sel {
		chosen[i] = true
	}
	var todo []engine.Candidate
	for i, cd := range cands {
		if chosen[i] {
			todo = append(todo, cd)
		} else {
			eng.Skip(cd, "ignored by you")
		}
	}
	if len(todo) == 0 {
		ui.Info("Nothing selected.")
		return done()
	}
	if f.dryRun {
		fmt.Println(ui.style(styleWarn, fmt.Sprintf("Dry run — would update %d item(s); nothing changed.", len(todo))))
		return done()
	}
	if !f.yes && !ui.Confirm(ctx, fmt.Sprintf("Update %d item(s) now?", len(todo))) {
		ui.Warn("aborted")
		return 1
	}

	rep.Applied = true
	eng.Apply(ctx, todo)
	code := done()
	if ctx.Err() != nil {
		ui.Warn("cancelled")
		return 130
	}
	return code
}

// finish prints the summary, saves the run log and returns the exit code.
func finish(eng *engine.Engine, ui *termUI) int {
	res := eng.Results()
	n := map[engine.Status]int{}
	for _, r := range res {
		n[r.Status]++
	}
	fmt.Println()
	head := fmt.Sprintf("Arcane update run — %s\n✔ %d done   ! %d warnings   ⏭ %d skipped   ✗ %d failed",
		time.Now().Format("2006-01-02 15:04"), n[engine.OK], n[engine.Warn], n[engine.Skip], n[engine.Fail])
	if ui.color {
		head = lipgloss.NewStyle().Border(lipgloss.RoundedBorder()).BorderForeground(lipgloss.Color("212")).
			Padding(0, 2).Bold(true).Render(head)
	}
	fmt.Println(head)

	sorted := append([]engine.Result(nil), res...)
	sort.SliceStable(sorted, func(i, j int) bool {
		if sorted[i].Status != sorted[j].Status {
			return sorted[i].Status > sorted[j].Status // warn, skip, ok, fail
		}
		return sorted[i].Agent < sorted[j].Agent
	})
	icons := map[engine.Status]string{engine.OK: "✔", engine.Skip: "⏭", engine.Warn: "!", engine.Fail: "✗"}
	for _, r := range sorted {
		fmt.Printf("%s  %-12.12s  %-50s  %s\n", icons[r.Status], r.Agent, r.Target, r.Detail)
	}
	if path, err := saveLog(res); err != nil {
		ui.Warn("couldn't save the run log: " + err.Error())
	} else if len(res) > 0 {
		ui.Info("(log: " + path + ")")
	}
	if n[engine.Fail] > 0 {
		return 2
	}
	return 0
}

// saveLog writes the results as last-run.tsv in the state dir (same format as the script).
func saveLog(res []engine.Result) (string, error) {
	dir, err := StateDir()
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	var b strings.Builder
	clean := strings.NewReplacer("\t", " ", "\n", " ")
	for _, r := range res {
		fmt.Fprintf(&b, "%s\t%s\t%s\t%s\n", r.Status, clean.Replace(r.Agent), clean.Replace(r.Target), clean.Replace(r.Detail))
	}
	path := filepath.Join(dir, "last-run.tsv")
	return path, os.WriteFile(path, []byte(b.String()), 0o644)
}
