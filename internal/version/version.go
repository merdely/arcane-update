// Package version says which arcane-update this is.
package version

import (
	"runtime/debug"
	"sync"
)

// Version is the release, bumped with each one. A build can override it with
// -ldflags "-X src.erdely.in/mike/arcane-update/internal/version.Version=…".
var Version = "1.0.4"

// String is "v1.0.3", plus the commit when the binary was built from a git checkout
// ("v1.0.3 (c766cb9)", "v1.0.3 (c766cb9, modified)").
var String = sync.OnceValue(func() string {
	s := "v" + Version
	if bi, ok := debug.ReadBuildInfo(); ok {
		s += vcs(bi.Settings)
	}
	return s
})

func vcs(settings []debug.BuildSetting) string {
	var rev string
	var modified bool
	for _, kv := range settings {
		switch kv.Key {
		case "vcs.revision":
			rev = kv.Value
		case "vcs.modified":
			modified = kv.Value == "true"
		}
	}
	if rev == "" {
		return ""
	}
	if len(rev) > 7 {
		rev = rev[:7]
	}
	if modified {
		return " (" + rev + ", modified)"
	}
	return " (" + rev + ")"
}
