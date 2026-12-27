# Arcane Update

Updates both patched and un-patched containers across every Arcane agent.

There are two versions with the same flags and behaviour:

- `arcane-update` — Go, talks to Arcane's REST API directly (no arcane-cli, jq,
  curl or gum needed). Build it with:

  ```sh
  go build -o arcane-update ./cmd/arcane-update
  go test ./...
  ```

- `arcane-update.sh` — the original bash script (needs arcane-cli, jq, curl, gum).

Both read the server URL and API key from `ARCANE_URL` / `ARCANE_API_KEY` (or
`ARCANE_TOKEN`), falling back to arcane-cli's `~/.config/arcanecli.yml`, and write
the run log to `~/.local/state/arcane-update/last-run.tsv`. Run either with `-h`
for the options.

The Go version needs Arcane v3 (`/api/agents/…` routes). Its code is split into
`internal/arcane` (REST client), `internal/engine` (discover → apply, shared with
the planned web UI), `internal/compose` and `internal/imageref` (compose rewriting
and image-ref matching), and `internal/cli` (the terminal front end).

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
