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
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"

	"src.erdely.in/mike/arcane-update/internal/arcane"
	"src.erdely.in/mike/arcane-update/internal/cli"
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
  --state-dir DIR         where run history is kept (default ~/.local/state/arcane-update)
  --keep N                runs kept in history (default 200)
  --debug DIR             save every raw Arcane API response into DIR
  -h, --help

Every option can also be set in the environment as ARCANE_UPDATE_<OPTION>, e.g.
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

func envBool(name string) bool {
	b, _ := strconv.ParseBool(env(name, "false"))
	return b
}

type serveFlags struct {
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
	fs.StringVar(&f.stateDir, "state-dir", env("STATE_DIR", ""), "")
	fs.IntVar(&f.keep, "keep", 200, "")
	fs.StringVar(&f.debugDir, "debug", env("DEBUG", ""), "")
	fs.Var(&f.origins, "trusted-origin", "")
	help := false
	fs.BoolVar(&help, "h", false, "")
	fs.BoolVar(&help, "help", false, "")
	if err := fs.Parse(args); err != nil {
		fmt.Fprint(stderr, serveUsage)
		return f, err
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
	s, err := New(Config{Auth: auth, TrustedOrigins: f.origins, NewClient: newClient,
		Base: cli.EnvOptions(), Store: store})
	if err != nil {
		return err
	}
	if auth.NoAuth {
		slog.Info("arcane-update serve", "arcane", cfg.URL, "state", f.stateDir)
		slog.Warn("AUTHENTICATION IS OFF (--no-auth): anyone who can reach " + f.listen + " can update containers")
		if !loopbackOnly(f.listen) {
			slog.Warn("--no-auth while listening beyond loopback; use --listen 127.0.0.1:8080 to keep it local")
		}
	} else {
		slog.Info("arcane-update serve", "arcane", cfg.URL, "state", f.stateDir, "trusted-proxies", f.trusted,
			"user-header", auth.UserHeader, "users", auth.Users, "groups", auth.Groups, "any-user", auth.AnyUser)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return s.Serve(ctx, f.listen)
}
