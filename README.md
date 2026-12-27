# Arcane Update

Updates both patched and un-patched containers across every Arcane agent.

There are two versions with the same flags and behaviour:

- `arcane-update` — Go, talks to Arcane's REST API directly (no arcane-cli, jq,
  curl or gum needed). Build it with `make` (or `go build -o arcane-update
  ./cmd/arcane-update`); `make help` lists the rest: `test`, `check` (gofmt, vet
  and race-detector tests), `dry-run`, `serve`, `serve-noauth`, `install`
  (to `~/.local/bin`, or `PREFIX=…`) and `clean`.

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

## Web UI

`arcane-update serve` does the same from a browser: pick agents and options, watch
the scan live, tick the updates to apply (or finish without changes, which is the
web's dry run), answer the patch-fallback question if one comes up, and cancel at
any point. Only one run happens at a time; anyone allowed in can watch it. Past runs
are kept in `~/.local/state/arcane-update/runs/` (`--state-dir`), and each run's
`/runs/<id>/json` has the full record. A run that finds updates and gets no choice
within an hour ends without applying anything.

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

Options: `--no-auto-patch` (old behaviour), `--patch-severity critical,high`
(only these severities trigger a patch).
