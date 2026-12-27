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
		pre, r, tail, q := m[1], m[2], "", ""
		if loc := trailing.FindStringIndex(r); loc != nil {
			tail, r = r[loc[0]:], r[:loc[0]]
		}
		if len(r) >= 2 && (r[0] == '"' || r[0] == '\'') && r[len(r)-1] == r[0] {
			q, r = r[:1], r[1:len(r)-1]
		}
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
