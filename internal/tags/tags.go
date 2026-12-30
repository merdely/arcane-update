// Package tags follows version tags for images whose compose service opts in with
// Arcane's updater labels (com.getarcaneapp.arcane.updater.strategy: tag, and the
// optional .constraint and .tag-pattern). Selection is Arcane's own tag policy, so a
// service moves to the same tag Arcane would pick; the tags come straight from the
// image's registry.
package tags

import (
	"context"
	"fmt"
	"strings"

	"kit.getarcane.app/updater/pkg/utils/tagpolicy"

	"src.erdely.in/mike/arcane-update/internal/imageref"
)

// Arcane's updater labels.
const (
	LabelStrategy   = "com.getarcaneapp.arcane.updater.strategy"
	LabelConstraint = "com.getarcaneapp.arcane.updater.constraint"
	LabelTagPattern = "com.getarcaneapp.arcane.updater.tag-pattern"
)

// Lister returns every tag of ref's repository.
type Lister func(ctx context.Context, ref string) ([]string, error)

// Policy is the tag policy a container's labels ask for.
func Policy(labels map[string]string) tagpolicy.Policy {
	return tagpolicy.Policy{
		Strategy:   strings.TrimSpace(labels[LabelStrategy]),
		Constraint: strings.TrimSpace(labels[LabelConstraint]),
		TagPattern: strings.TrimSpace(labels[LabelTagPattern]),
	}
}

// Follows reports whether labels make ref follow version tags (as Arcane decides it:
// strategy tag, a constraint or a pattern, or strategy auto on a full version). An
// invalid policy is an error.
func Follows(ref string, labels map[string]string) (bool, error) {
	p := Policy(labels)
	if p == (tagpolicy.Policy{}) {
		return false, nil
	}
	r, err := tagpolicy.Resolve(ref, p)
	if err != nil {
		return false, fmt.Errorf("invalid updater labels on %s: %w", ref, err)
	}
	return r.Strategy == "tag", nil
}

// Newer is the newest tag of ref's repository its labels allow, or "" when ref's own
// tag is the newest.
func Newer(ctx context.Context, list Lister, ref string, labels map[string]string) (string, error) {
	p, err := tagpolicy.Resolve(ref, Policy(labels))
	if err != nil {
		return "", fmt.Errorf("invalid updater labels on %s: %w", ref, err)
	}
	all, err := list(ctx, ref)
	if err != nil {
		return "", fmt.Errorf("couldn't list the tags of %s: %w", imageref.Repo(ref), err)
	}
	cur := imageref.Tag(ref)
	sel, err := tagpolicy.Select(cur, all, p)
	if err != nil {
		return "", fmt.Errorf("tag policy for %s: %w", ref, err)
	}
	if sel == cur {
		return "", nil
	}
	return sel, nil
}
