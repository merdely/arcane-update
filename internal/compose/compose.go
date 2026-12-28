// Package compose rewrites image: lines in a compose file without touching anything
// else (comments, quoting and layout are kept).
package compose

import (
	"regexp"
	"strings"

	"src.erdely.in/mike/arcane-update/internal/imageref"
)

// Mode says which way Retarget moves an image.
type Mode string

const (
	Patch   Mode = "patch"   // ref → ref-<suffix> (":latest-<suffix>" if untagged)
	Unpatch Mode = "unpatch" // ref-<suffix> → ref
)

var (
	imageLine = regexp.MustCompile(`^(\s*image:\s*)(.*)$`)
	trailing  = regexp.MustCompile(`\s+(#.*)?$`)
)

// Retarget rewrites every image: line that refers to from (docker.io/, library/ and an
// implicit :latest don't matter; the file keeps its own spelling). It returns the new
// content and how many lines changed.
func Retarget(content, from string, mode Mode, suffix string) (string, int) {
	sfx := "-" + suffix
	lines := strings.Split(content, "\n")
	n := 0
	for i, l := range lines {
		m := imageLine.FindStringSubmatch(l)
		if m == nil {
			continue
		}
		pre := m[1]
		r, q, tail := split(m[2])
		if !imageref.Equal(r, from) {
			continue
		}
		to := r
		if mode == Patch {
			if imageref.HasTag(r) {
				to = r + sfx
			} else {
				to = r + ":latest" + sfx
			}
		} else {
			to = strings.TrimSuffix(r, sfx)
		}
		lines[i] = pre + q + to + q + tail
		n++
	}
	return strings.Join(lines, "\n"), n
}

// split takes an image: value apart into the ref, its quote character and whatever
// trails it (spaces, a comment).
func split(v string) (ref, quote, tail string) {
	if loc := trailing.FindStringIndex(v); loc != nil {
		tail, v = v[loc[0]:], v[:loc[0]]
	}
	if len(v) >= 2 && (v[0] == '"' || v[0] == '\'') && v[len(v)-1] == v[0] {
		quote, v = v[:1], v[1:len(v)-1]
	}
	return v, quote, tail
}

// Has reports whether an image: line refers to ref.
func Has(content, ref string) bool {
	for _, l := range strings.Split(content, "\n") {
		if m := imageLine.FindStringSubmatch(l); m != nil {
			if r, _, _ := split(m[2]); imageref.Equal(r, ref) {
				return true
			}
		}
	}
	return false
}

// ImageLines lists the values of every image: line (for error messages).
func ImageLines(content string) []string {
	var out []string
	for _, l := range strings.Split(content, "\n") {
		if m := imageLine.FindStringSubmatch(l); m != nil {
			out = append(out, strings.TrimSpace(m[2]))
		}
	}
	return out
}
