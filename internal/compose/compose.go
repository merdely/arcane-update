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
// implicit :latest don't matter; the file keeps its own spelling) to its -suffix tag
// (Patch) or back to the plain tag (Unpatch). It returns the new content and how many
// lines changed.
func Retarget(content, from string, mode Mode, suffix string) (string, int) {
	to := imageref.Upstream(from, suffix)
	if mode == Patch {
		to = imageref.Patched(from, suffix)
	}
	return Move(content, from, imageref.Tag(to))
}

// Move gives every image: line that refers to from the tag tag, keeping the line's
// spelling of the repository, its quotes and its comment. It returns the new content
// and how many lines changed.
func Move(content, from, tag string) (string, int) {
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
		lines[i] = pre + q + imageref.WithTag(r, tag) + q + tail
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

var (
	keyLine    = regexp.MustCompile(`^(\s*)([\w.-]+):(\s.*)?$`)
	pullPolicy = regexp.MustCompile(`^\s*pull_policy:\s*(.*)$`)
)

// PullingService finds a service whose image: is ref and whose pull_policy makes
// compose pull it on every deploy (always, or a refresh window: daily, weekly,
// every_<duration>). A local-only image such as a -patched tag can't be deployed then.
// It returns the service name and its pull_policy, or "" when there's none.
func PullingService(content, ref string) (service, policy string) {
	lines := strings.Split(content, "\n")
	for i, l := range lines {
		m := imageLine.FindStringSubmatch(l)
		if m == nil {
			continue
		}
		if r, _, _ := split(m[2]); !imageref.Equal(r, ref) {
			continue
		}
		ind := indent(l)
		// the service is the nearest key above with less indentation
		start, name := -1, ""
		for j := i - 1; j >= 0; j-- {
			if k := keyLine.FindStringSubmatch(lines[j]); k != nil && len(k[1]) < ind {
				start, name = j, k[2]
				break
			}
		}
		if start < 0 {
			continue
		}
		for j := start + 1; j < len(lines); j++ {
			t := strings.TrimSpace(lines[j])
			if t == "" || strings.HasPrefix(t, "#") {
				continue
			}
			if indent(lines[j]) < ind {
				break
			}
			if indent(lines[j]) != ind {
				continue
			}
			if p := pullPolicy.FindStringSubmatch(lines[j]); p != nil {
				v, _, _ := split(p[1])
				if pullsEveryTime(v) {
					return name, v
				}
			}
		}
	}
	return "", ""
}

func pullsEveryTime(policy string) bool {
	p := strings.ToLower(policy)
	return p == "always" || p == "daily" || p == "weekly" || strings.HasPrefix(p, "every_")
}

func indent(l string) int { return len(l) - len(strings.TrimLeft(l, " \t")) }
