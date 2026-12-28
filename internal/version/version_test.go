package version

import (
	"runtime/debug"
	"strings"
	"testing"
)

func TestString(t *testing.T) {
	if s := String(); !strings.HasPrefix(s, "v"+Version) {
		t.Errorf("String() = %q", s)
	}
	for _, tc := range []struct {
		in   []debug.BuildSetting
		want string
	}{
		{nil, ""},
		{[]debug.BuildSetting{{Key: "vcs.revision", Value: "c766cb9d0123"}}, " (c766cb9)"},
		{[]debug.BuildSetting{{Key: "vcs.revision", Value: "c766cb9d0123"}, {Key: "vcs.modified", Value: "true"}}, " (c766cb9, modified)"},
	} {
		if got := vcs(tc.in); got != tc.want {
			t.Errorf("vcs(%v) = %q, want %q", tc.in, got, tc.want)
		}
	}
}
