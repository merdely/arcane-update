# Arcane Update

A script that uses arcane-cli to update both patched and un-patched containers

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
