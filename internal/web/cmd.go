package web

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/netip"
	"net/url"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"src.erdely.in/mike/arcane-update/internal/arcane"
	"src.erdely.in/mike/arcane-update/internal/cli"
	"src.erdely.in/mike/arcane-update/internal/engine"
	"src.erdely.in/mike/arcane-update/internal/notify"
	"src.erdely.in/mike/arcane-update/internal/version"
)

const serveUsage = `usage: arcane-update serve [options]

Runs the web UI. Put it behind a reverse proxy that authenticates users (OIDC through
forward-auth: Authelia, Authentik, oauth2-proxy, …) and passes the user in a header.

  --listen ADDR           address to listen on (default :8080)
  --trusted-proxies LIST  CIDRs/addresses of the proxy; the user header is only
                          believed from these (default 127.0.0.1,::1)
  --user-header NAME      header with the authenticated user (default Remote-User)
  --groups-header NAME    header with the user's groups (default Remote-Groups;
                          "," or "|" separated; "" to ignore groups)
  --allow-users LIST      users allowed in (comma separated)
  --allow-groups LIST     groups allowed in (comma separated)
  --allow-any-user        let in every user the proxy authenticated
  --no-auth               FOR TESTING: no authentication at all; anyone who can reach
                          the port can apply updates (the trusted-proxy and allow
                          settings are ignored)
  --no-auth-user NAME     the name runs are recorded under with --no-auth (default
                          anonymous)
  --trusted-origin URL    an extra origin allowed to POST (repeatable; same-origin
                          requests are always allowed)
  --choose-timeout DUR    how long found updates wait for a choice (default 1h)
  --public-url URL        the UI's external URL (https://arcane-update.example), so
                          notifications link to the run

Scheduled runs:
  --schedule CRON         start a run on this schedule: 5-field cron ("30 4 * * *")
                          or @hourly/@daily/@weekly/@monthly, in the TZ timezone
  --schedule-mode MODE    plan: find updates, notify, wait for someone to choose
                          (default); apply: apply everything found, like -y
  --schedule-agents LIST  only these agents (default all)
  --schedule-fallback F   apply mode, when re-patching fails: never (default, stay
                          on the old patched image) or always (switch to unpatched)
  --schedule-wait DUR     plan mode: how long updates wait for a choice (default 12h)

Notifications (ntfy):
  --ntfy-topic TOPIC      topic to publish to; a full URL (https://ntfy.example/topic)
                          sets the server too
  --ntfy-server URL       ntfy server (default https://ntfy.sh)
  --ntfy-on WHEN          changes (default: applied updates, problems, updates found
                          by the schedule), problems (warnings/failures) or always
  Access: ARCANE_UPDATE_NTFY_TOKEN (or _TOKEN_FILE), or _USER and _PASSWORD.
  Scheduled plans always notify when they find updates.

  --state-dir DIR         where run history is kept (default ~/.local/state/arcane-update)
  --keep N                runs kept in history (default 200)
  --debug DIR             save every raw Arcane API response into DIR
  --version               print the version and exit
  -h, --help

Every option but --version and --help can also be set in the environment as ARCANE_UPDATE_<OPTION>, e.g.
ARCANE_UPDATE_ALLOW_GROUPS=admins. Arcane's URL and key, the patch suffix,
PATCH_SEVERITY and timeouts are read as for the command line (arcane-update --help).
One of --allow-users, --allow-groups, --allow-any-user or --no-auth is required.
`

type multi []string

func (m *multi) String() string     { return fmt.Sprint(*m) }
func (m *multi) Set(v string) error { *m = append(*m, v); return nil }

func env(name, def string) string {
	if v, ok := os.LookupEnv("ARCANE_UPDATE_" + name); ok {
		return v
	}
	return def
}

func envInt(name string, def int) int {
	if n, err := strconv.Atoi(env(name, "")); err == nil && n > 0 {
		return n
	}
	return def
}

func envDuration(name string, def time.Duration) time.Duration {
	if d, err := time.ParseDuration(env(name, "")); err == nil {
		return d
	}
	return def
}

func envBool(name string) bool {
	b, _ := strconv.ParseBool(env(name, "false"))
	return b
}

type serveFlags struct {
	chooseTimeout, scheduleWait                                     time.Duration
	publicURL, schedule, scheduleMode, scheduleAgents, scheduleFall string
	ntfy                                                            notify.Config

	listen, trusted, userHeader, groupsHeader, users, groups, stateDir, debugDir string
	anyUser, noAuth                                                              bool
	noAuthUser                                                                   string
	keep                                                                         int
	origins                                                                      multi
}

func parseServeFlags(args []string, stderr io.Writer) (serveFlags, error) {
	var f serveFlags
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.StringVar(&f.listen, "listen", env("LISTEN", ":8080"), "")
	fs.StringVar(&f.trusted, "trusted-proxies", env("TRUSTED_PROXIES", "127.0.0.1,::1"), "")
	fs.StringVar(&f.userHeader, "user-header", env("USER_HEADER", "Remote-User"), "")
	fs.StringVar(&f.groupsHeader, "groups-header", env("GROUPS_HEADER", "Remote-Groups"), "")
	fs.StringVar(&f.users, "allow-users", env("ALLOW_USERS", ""), "")
	fs.StringVar(&f.groups, "allow-groups", env("ALLOW_GROUPS", ""), "")
	fs.BoolVar(&f.anyUser, "allow-any-user", envBool("ALLOW_ANY_USER"), "")
	fs.BoolVar(&f.noAuth, "no-auth", envBool("NO_AUTH"), "")
	fs.StringVar(&f.noAuthUser, "no-auth-user", env("NO_AUTH_USER", "anonymous"), "")
	fs.DurationVar(&f.chooseTimeout, "choose-timeout", envDuration("CHOOSE_TIMEOUT", time.Hour), "")
	fs.StringVar(&f.publicURL, "public-url", env("PUBLIC_URL", ""), "")
	fs.StringVar(&f.schedule, "schedule", env("SCHEDULE", ""), "")
	fs.StringVar(&f.scheduleMode, "schedule-mode", env("SCHEDULE_MODE", ModePlan), "")
	fs.StringVar(&f.scheduleAgents, "schedule-agents", env("SCHEDULE_AGENTS", ""), "")
	fs.StringVar(&f.scheduleFall, "schedule-fallback", env("SCHEDULE_FALLBACK", string(engine.FallbackNever)), "")
	fs.DurationVar(&f.scheduleWait, "schedule-wait", envDuration("SCHEDULE_WAIT", 12*time.Hour), "")
	f.ntfy = notify.EnvConfig()
	fs.StringVar(&f.ntfy.Topic, "ntfy-topic", f.ntfy.Topic, "")
	fs.StringVar(&f.ntfy.Server, "ntfy-server", f.ntfy.Server, "")
	fs.StringVar(&f.ntfy.When, "ntfy-on", f.ntfy.When, "")
	fs.StringVar(&f.stateDir, "state-dir", env("STATE_DIR", ""), "")
	fs.IntVar(&f.keep, "keep", envInt("KEEP", 200), "")
	fs.StringVar(&f.debugDir, "debug", env("DEBUG", ""), "")
	fs.Var(&f.origins, "trusted-origin", "")
	help, ver := false, false
	fs.BoolVar(&help, "h", false, "")
	fs.BoolVar(&help, "help", false, "")
	fs.BoolVar(&ver, "version", false, "")
	if err := fs.Parse(args); err != nil {
		fmt.Fprint(stderr, serveUsage)
		return f, err
	}
	if ver {
		fmt.Println("arcane-update " + version.String())
		return f, flag.ErrHelp
	}
	if help {
		fmt.Fprint(os.Stdout, serveUsage)
		return f, flag.ErrHelp
	}
	if fs.NArg() > 0 {
		fmt.Fprint(stderr, serveUsage)
		return f, fmt.Errorf("unexpected argument %q", fs.Arg(0))
	}
	if len(f.origins) == 0 {
		f.origins = splitList(env("TRUSTED_ORIGIN", ""))
	}
	return f, nil
}

// authFrom builds the Auth, refusing a setup that would let anyone in by accident.
func authFrom(f serveFlags) (Auth, error) {
	if f.noAuth {
		return Auth{NoAuth: true, NoAuthUser: cmpOr(strings.TrimSpace(f.noAuthUser), "anonymous")}, nil
	}
	tp, err := ParsePrefixes(f.trusted)
	if err != nil {
		return Auth{}, err
	}
	if len(tp) == 0 {
		return Auth{}, errors.New("--trusted-proxies is empty: no request could be trusted")
	}
	if f.userHeader == "" {
		return Auth{}, errors.New("--user-header is empty")
	}
	a := Auth{Trusted: tp, UserHeader: f.userHeader, GroupsHeader: f.groupsHeader,
		Users: splitList(f.users), Groups: splitGroups(f.groups), AnyUser: f.anyUser}
	if !a.AnyUser && len(a.Users) == 0 && len(a.Groups) == 0 {
		return Auth{}, errors.New("nobody is allowed in: set --allow-users, --allow-groups or --allow-any-user (or --no-auth for testing)")
	}
	return a, nil
}

// loopbackOnly says whether addr only listens on a loopback address.
func loopbackOnly(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return false
	}
	if host == "localhost" {
		return true
	}
	ip, err := netip.ParseAddr(host)
	return err == nil && ip.IsLoopback()
}

func cmpOr(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// scheduleFrom builds the schedule (nil when there is none).
func scheduleFrom(f serveFlags, base engine.Options) (*Schedule, error) {
	if strings.TrimSpace(f.schedule) == "" {
		return nil, nil
	}
	c, err := ParseCron(f.schedule)
	if err != nil {
		return nil, err
	}
	sc := &Schedule{Cron: c, Mode: strings.ToLower(f.scheduleMode), Wait: f.scheduleWait,
		Options: RunOptions{Agents: splitList(f.scheduleAgents), Refresh: true, AutoPatch: base.AutoPatch,
			Severity: base.Severity, Fallback: engine.Fallback(strings.ToLower(f.scheduleFall))}}
	if sc.Mode != ModePlan && sc.Mode != ModeApply {
		return nil, fmt.Errorf("--schedule-mode must be plan or apply, not %q", f.scheduleMode)
	}
	switch sc.Options.Fallback {
	case engine.FallbackNever, engine.FallbackAlways:
	case engine.FallbackAsk:
		if sc.Mode == ModeApply {
			return nil, errors.New("--schedule-fallback ask needs someone to answer; use never or always with apply mode")
		}
	default:
		return nil, fmt.Errorf("--schedule-fallback must be never or always, not %q", f.scheduleFall)
	}
	if sc.Wait <= 0 {
		return nil, errors.New("--schedule-wait must be positive")
	}
	return sc, nil
}

// Main is "arcane-update serve"; it returns the exit code.
func Main(args []string) int {
	f, err := parseServeFlags(args, os.Stderr)
	if errors.Is(err, flag.ErrHelp) {
		return 0
	}
	if err == nil {
		err = serve(f)
	}
	if err != nil {
		slog.Error(err.Error())
		return 1
	}
	return 0
}

func serve(f serveFlags) error {
	auth, err := authFrom(f)
	if err != nil {
		return err
	}
	cfg, err := cli.LoadConfig()
	if err != nil {
		return err
	}
	if f.stateDir == "" {
		if f.stateDir, err = cli.StateDir(); err != nil {
			return err
		}
	}
	if f.keep < 1 {
		return errors.New("--keep must be at least 1")
	}
	store, err := OpenStore(f.stateDir, f.keep)
	if err != nil {
		return err
	}
	if f.debugDir != "" {
		if err := os.MkdirAll(f.debugDir, 0o700); err != nil {
			return err
		}
	}
	newClient := func() *arcane.Client {
		c := cfg.Client()
		c.DebugDir = f.debugDir
		return c
	}
	base := cli.EnvOptions()
	sched, err := scheduleFrom(f, base)
	if err != nil {
		return err
	}
	ntfy, err := notify.New(f.ntfy)
	if err != nil {
		return err
	}
	if f.publicURL != "" {
		if u, err := url.Parse(f.publicURL); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return fmt.Errorf("--public-url %q: want https://host", f.publicURL)
		}
	}
	if f.chooseTimeout <= 0 {
		return errors.New("--choose-timeout must be positive")
	}
	s, err := New(Config{Auth: auth, TrustedOrigins: f.origins, NewClient: newClient,
		Base: base, Store: store, ChooseTimeout: f.chooseTimeout, Notify: ntfy, PublicURL: f.publicURL, Schedule: sched})
	if err != nil {
		return err
	}
	if auth.NoAuth {
		slog.Info("arcane-update serve", "version", version.String(), "arcane", cfg.URL, "state", f.stateDir)
		slog.Warn("AUTHENTICATION IS OFF (--no-auth): anyone who can reach " + f.listen + " can update containers")
		if !loopbackOnly(f.listen) {
			slog.Warn("--no-auth while listening beyond loopback; use --listen 127.0.0.1:8080 to keep it local")
		}
	} else {
		slog.Info("arcane-update serve", "version", version.String(), "arcane", cfg.URL, "state", f.stateDir, "trusted-proxies", f.trusted,
			"user-header", auth.UserHeader, "users", auth.Users, "groups", auth.Groups, "any-user", auth.AnyUser)
	}
	if sched != nil {
		slog.Info("scheduled runs", "schedule", sched.Cron.String(), "mode", sched.Mode, "agents", sched.Options.Agents,
			"fallback", sched.Options.Fallback)
	}
	if ntfy != nil {
		slog.Info("notifications", "ntfy", ntfy.String(), "on", ntfy.When)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return s.Serve(ctx, f.listen)
}
