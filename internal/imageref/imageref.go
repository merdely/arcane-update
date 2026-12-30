// Package imageref handles the image-reference spelling differences that matter when
// comparing refs from Docker, Arcane and compose files.
package imageref

import (
	"regexp"
	"strings"
)

var dockerHub = regexp.MustCompile(`^(docker\.io|index\.docker\.io|registry-1\.docker\.io)/`)

// Normalize drops the implicit Docker Hub registry and library/ namespace and adds
// an implicit :latest, so "docker.io/library/nginx" and "nginx:latest" compare equal.
func Normalize(ref string) string {
	r := dockerHub.ReplaceAllString(ref, "")
	r = strings.TrimPrefix(r, "library/")
	if !strings.Contains(r, "@") && !HasTag(r) {
		r += ":latest"
	}
	return r
}

// Equal compares two refs after Normalize.
func Equal(a, b string) bool { return Normalize(a) == Normalize(b) }

// HasTag reports whether ref has an explicit tag (a ':' after the last '/').
func HasTag(ref string) bool {
	last := ref[strings.LastIndex(ref, "/")+1:]
	return strings.Contains(last, ":")
}

// Patched is the tag Arcane/Copacetic gives the patched copy of ref ("" for
// digest-pinned refs, which have no tag to suffix).
func Patched(ref, suffix string) string {
	if strings.Contains(ref, "@") {
		return ""
	}
	if HasTag(ref) {
		return ref + "-" + suffix
	}
	return ref + ":latest-" + suffix
}

// IsPatched reports whether ref is a -<suffix> tag.
func IsPatched(ref, suffix string) bool { return strings.HasSuffix(ref, "-"+suffix) }

// Upstream strips the -<suffix> from a patched ref.
func Upstream(ref, suffix string) string { return strings.TrimSuffix(ref, "-"+suffix) }

// Name is the last path component without tag or digest ("ghcr.io/a/b:1" → "b"),
// which is what Arcane's search matches on.
func Name(ref string) string {
	n := ref[strings.LastIndex(ref, "/")+1:]
	if i := strings.IndexAny(n, ":@"); i >= 0 {
		n = n[:i]
	}
	return n
}

// Repo is ref without tag or digest.
func Repo(ref string) string {
	if i := strings.Index(ref, "@"); i >= 0 {
		ref = ref[:i]
	}
	if HasTag(ref) {
		ref = ref[:strings.LastIndex(ref, ":")]
	}
	return ref
}

// Tag is ref's tag ("latest" when it has none; "" for a digest-pinned ref).
func Tag(ref string) string {
	if strings.Contains(ref, "@") {
		return ""
	}
	if !HasTag(ref) {
		return "latest"
	}
	return ref[strings.LastIndex(ref, ":")+1:]
}

// WithTag is ref with its tag (or digest) replaced by tag.
func WithTag(ref, tag string) string { return Repo(ref) + ":" + tag }

var imageIDRe = regexp.MustCompile(`^(sha256:)?[0-9a-f]{64}$`)

// IsImageID reports whether s is a bare image ID rather than a reference. Docker lists a
// container by its image ID once its tag has moved on to a newer image.
func IsImageID(s string) bool { return imageIDRe.MatchString(s) }
