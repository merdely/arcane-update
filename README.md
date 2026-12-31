# Arcane Update

Updates both patched and un-patched containers across every Arcane agent.

There are two versions with the same flags and behaviour:

- `arcane-update` — Go, talks to Arcane's REST API directly (no arcane-cli, jq,
  curl or gum needed). Build it with `make` (or `go build -o arcane-update
  ./cmd/arcane-update`); `make help` lists the rest: `test`, `check` (gofmt, vet
  and race-detector tests), `dry-run`, `serve`, `serve-noauth`, `man`, `install`
  (binary to `~/.local/bin` and man page to `~/.local/share/man/man1`, or
  `PREFIX=…`) and `clean`. `man ./man/arcane-update.1` documents every option.

- `arcane-update.sh` — the original bash script (needs arcane-cli, jq, curl, gum).

Both read the server URL and API key from `ARCANE_URL` / `ARCANE_API_KEY` (or
`ARCANE_TOKEN`), falling back to arcane-cli's `~/.config/arcanecli.yml`, and write
the run log to `~/.local/state/arcane-update/last-run.tsv`. Run either with `-h`
for the options.

The Go version needs Arcane v3 (`/api/agents/…` routes). Its code is split into
`internal/arcane` (REST client), `internal/engine` (discover → apply, shared by
both front ends), `internal/compose` and `internal/imageref` (compose rewriting
and image-ref matching), `internal/cli` (the terminal front end) and `internal/web`
(the web UI).

`arcane-update --version` prints the version (`v1.0.3`, plus the commit when built
from a git checkout, e.g. `v1.0.3 (c766cb9)`). It is also the first line of every
run's log, the first line `serve` logs at startup, and the web UI's page footer.
It lives in `internal/version`, the man page and the Dockerfile; `make bump`
raises the patch level in all three and commits it as `chore: bump version to
vX.Y.Z` (`make bump VERSION=1.1.0` for any other version). Then tag the commit
(`git tag v1.1.0`); the Dockerfile builds from that tag.

### Releases and mirrors

Pushing a tag like `v1.2.1` runs `.forgejo/workflows/build-release.yml`. It runs
`make check`, builds static binaries for Linux (amd64, arm64), macOS (amd64, arm64),
FreeBSD (amd64) and OpenBSD (amd64), and publishes the release. Each
`arcane-update_<version>_<os>_<arch>.tar.gz` holds the binary, this README and the
man page, and `arcane-update_<version>_checksums.txt` lists their SHA-256 sums. The
tag must match the version in `internal/version/version.go` (`make version` prints
it). `make dist` builds the same files in `dist/release/`.

The same files then go to every mirror that is set up with `MIRROR_*` variables and
secrets, along with the code; see the action `custom-mirror-push`.
`.forgejo/workflows/mirror.yml` pushes the code after every push to `main`. Only
src.erdely.in runs either workflow; mirrors build nothing themselves.

Running the workflow again for a tag that is already published from the same commit
builds nothing: it uses the published files and only updates the mirrors. Tick
`rebuild` under "Run workflow" to build anyway.

## Web UI

`arcane-update serve` does the same from a browser: pick agents and options, watch
the scan live, tick the updates to apply (or finish without changes, which is the
web's dry run), answer the patch-fallback question if one comes up, and cancel at
any point. Only one run happens at a time; anyone allowed in can watch it. Past runs
are kept in `~/.local/state/arcane-update/runs/` (`--state-dir`), and each run's
`/runs/<id>/json` has the full record. A run that finds updates and gets no choice
within an hour ends without applying anything.

"Apply everything found without asking" is the web's `--yes`: the run applies every
update it finds without waiting for a choice, and "ask me" for a failed re-patch
becomes "switch to the unpatched image". The find-updates form remembers its last
use in a cookie (options, severities, fallback, that checkbox, and which agents
were unchecked; agents added later start out checked).

On a run page the status, question and choices stay at the top and the log scrolls
in its own box below them. "Follow the log" (on by default, also remembered) keeps
the newest line in view; scroll up and it pauses until you're back at the end.
"Expand" lets the log take the whole run area ("Collapse" or Esc brings the rest
back; remembered too). A page with a question or the update list to choose from
always opens collapsed.

It has no login of its own. Run it behind a reverse proxy that authenticates users
with OIDC through forward-auth (Authelia, Authentik, oauth2-proxy, …) and passes
the user in `Remote-User` (and groups in `Remote-Groups`). Then:

- `--trusted-proxies` (default `127.0.0.1,::1`) lists the proxy's addresses. The
  user header is only believed on connections from them; anything else gets a 403.
  Don't publish the port anywhere the proxy isn't the only way in.
- `--allow-users` / `--allow-groups` say who may use it (`--allow-any-user` lets in
  everyone the proxy authenticated). One of them is required.
- The proxy must never pass on a `Remote-User`/`Remote-Groups` header sent by the
  client: it has to drop them, or overwrite them with the auth server's answer.
- POSTs from other sites are refused (Go's `http.CrossOriginProtection`); add
  `--trusted-origin` only if the proxy rewrites the Host header.

```sh
ARCANE_UPDATE_ALLOW_GROUPS=admins ARCANE_UPDATE_TRUSTED_PROXIES=172.18.0.0/16 \
  ./arcane-update serve --listen :8080
```

For testing without a proxy, `--no-auth` (or `make serve-noauth`, which listens on
`127.0.0.1:8080`) turns authentication off: every request is `--no-auth-user`
(default `anonymous`), the page header shows a red "no auth" badge, and the log
warns at startup — loudly if the address isn't loopback-only. Anyone who can reach
the port can apply updates, so keep it on localhost or an SSH tunnel.

`/healthz` answers without auth for container health checks. Every flag can also
be set as `ARCANE_UPDATE_<FLAG>`; see `arcane-update serve --help`.

## Schedules and notifications

`serve` can start runs on a cron schedule (`--schedule "30 4 * * *"`, or `@daily`
etc.; times are in `TZ`):

- `--schedule-mode plan` (default) finds updates, sends a notification linking to
  the run, and waits up to `--schedule-wait` (12h) for someone to pick what to
  apply. If nobody does, nothing is applied.
- `--schedule-mode apply` applies everything it finds, like the CLI's `-y`. When
  re-patching a `-patched` image fails it stays on the old patched image
  (`--schedule-fallback never`) unless you choose `always`.

A scheduled run that comes due while another run is going is skipped (and
notified). `--schedule-agents` limits scheduled runs to some agents.

Both the CLI and `serve` can report runs to [ntfy](https://ntfy.sh):

| Variable (serve flag) | |
|---|---|
| `ARCANE_UPDATE_NTFY_TOPIC` (`--ntfy-topic`) | topic; a full URL like `https://ntfy.example/arcane` sets the server too. Notifications are off without it |
| `ARCANE_UPDATE_NTFY_SERVER` (`--ntfy-server`) | server, default `https://ntfy.sh` |
| `ARCANE_UPDATE_NTFY_TOKEN` / `_TOKEN_FILE` | access token, or |
| `ARCANE_UPDATE_NTFY_USER` / `_PASSWORD` | basic auth |
| `ARCANE_UPDATE_NTFY_ON` (`--ntfy-on`) | `changes` (default), `problems` or `always` |

`changes` sends a notification when updates were applied, something warned or
failed, or a run nobody was watching (cron, schedule) found updates. `problems`
sends only for warnings and failures. `always` sends for every run. Scheduled
plans always send when they find updates, since they are waiting for you. With
`--public-url` (e.g. `https://arcane-update.erdely.in`) notifications link to the
run. `arcane-update --no-notify` skips the notification for one CLI run.

## Running it in Docker

`make docker` (or `docker build -t arcane-update .`) builds a small static image
(distroless, non-root, multi-arch with `docker buildx`). It runs `serve` on :8080,
keeps run history in the `/data` volume, and checks its own health with
`arcane-update healthcheck`. The base images are build args (`GO_IMAGE`,
`BASE_IMAGE`). The CLI works from it too: `docker run --rm -it -e ARCANE_URL=… -e
ARCANE_API_KEY=… arcane-update -n`. `ARCANE_API_KEY_FILE` (and `ARCANE_TOKEN_FILE`)
read the key from a file, e.g. a Docker secret.

`deploy/compose.example.yaml` and `deploy/Caddyfile.example` put it behind Caddy
with Authentik forward-auth at `https://arcane-update.erdely.in`:

1. In Authentik, create an application with a **Proxy Provider** in **Forward auth
   (single application)** mode, external host `https://arcane-update.erdely.in`.
   Restrict it to the right group (policy binding) and add it to the outpost (the
   embedded one is fine).
2. Put the Arcane API key in `arcane_api_key` next to the compose file, set the
   `CHANGE` values (allowed groups, Caddy's address for
   `ARCANE_UPDATE_TRUSTED_PROXIES`, the proxy network, `TZ`) and start it. It
   publishes no ports; only Caddy reaches it.
3. Add the Caddyfile block and reload Caddy.

Authentik sends the user in `X-Authentik-Username` and the groups, `|`-separated,
in `X-Authentik-Groups`; the compose file points `ARCANE_UPDATE_USER_HEADER` /
`ARCANE_UPDATE_GROUPS_HEADER` at them. The Caddyfile strips both from incoming
requests before forward-auth, because Caddy before 2.11.2 passed a client's own
copy through when the auth response lacked one.

## Vulnerability patching

Every newly pulled image is scanned with Arcane's vulnerability scanner. When the
scan finds vulnerabilities that Copacetic can fix (OS packages with a fixed
version, not ignored), the script:

1. patches the image into `<ref>-patched` (Arcane's report mode, using the scan),
2. switches the project's compose `image:` line to the `-patched` tag, and
3. deploys the project (`projects up`, falling back to `redeploy`).

Deploys are queued: each project is deployed once, after all of its images have
been handled, even when several of them changed. Afterwards the script checks
that every updated container runs its new image (force-recreating once if not).

If the new image has nothing fixable, the service is updated normally. If an
already-patched image's new upstream has nothing fixable, its compose file is
switched back to the plain upstream tag. If the patch fails, the service is
updated unpatched and the run reports a warning.

Standalone containers (not in a compose project) are never switched to a patched tag.

A `-patched` tag exists only on the agent, so compose can't pull it. Services whose
`pull_policy` pulls on every deploy (`always`, `daily`, `weekly`, `every_…`) are
therefore never switched to `-patched` (the Go version updates them unpatched and
says which line to change). If such a service already uses `-patched`, the run
fails with the same advice instead of trying a deploy that can't work. Arcane lets
a service's `pull_policy` override the policy the deploy asks for. Remove the line
or set it to `missing` to have the service patched.

### Pinned versions

Images pinned to a version (`atuin:18.29`) normally only get new digests of that
tag. To follow newer version tags, give the compose service Arcane's updater labels:

```yaml
    labels:
      com.getarcaneapp.arcane.updater.strategy: tag
      # optional: com.getarcaneapp.arcane.updater.constraint: '<19'
      # optional: com.getarcaneapp.arcane.updater.tag-pattern: '(?P<version>\d+\.\d+)-alpine'
```

Without a constraint a service stays within its major version (its minor for `0.x`),
and a tag only moves to tags with as many parts (`18.29` → `18.30`, not `18.30.1`).
Such a service is updated like any other: the new tag is pulled, scanned and, with
fixable vulnerabilities, patched, and compose moves to `<new tag>-patched` (or to the
plain new tag when there's nothing to fix). With `--yes` that happens without asking.

For plain tags Arcane finds the newer tag. For `-patched` ones it only checks the local
build, so arcane-update reads the service's labels and lists the upstream's tags
itself, from the registry: anonymously, or with the credentials in your Docker config
(`~/.docker/config.json` "auths", or `$DOCKER_CONFIG`). Selection is Arcane's own tag
policy code, so both pick the same tag.

Options: `--no-auto-patch` (old behaviour), `--patch-severity critical,high`
(only these severities trigger a patch).
