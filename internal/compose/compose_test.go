package compose

import "testing"

func TestRetarget(t *testing.T) {
	for _, tc := range []struct {
		name, in, from string
		mode           Mode
		want           string
		n              int
	}{
		{"plain", "    image: nginx:1.25\n", "docker.io/library/nginx:1.25", Patch, "    image: nginx:1.25-patched\n", 1},
		{"implicit latest", "  image: advplyr/audiobookshelf\n", "docker.io/advplyr/audiobookshelf:latest", Patch, "  image: advplyr/audiobookshelf:latest-patched\n", 1},
		{"quotes and comment kept", "  image: \"ghcr.io/foo/bar:1.0\"   # keep me\n", "ghcr.io/foo/bar:1.0", Patch, "  image: \"ghcr.io/foo/bar:1.0-patched\"   # keep me\n", 1},
		{"unpatch", "  image: 'ghcr.io/foo/bar:1.0-patched'\n", "ghcr.io/foo/bar:1.0-patched", Unpatch, "  image: 'ghcr.io/foo/bar:1.0'\n", 1},
		{"other images untouched", "  a:\n    image: postgres:16\n  b:\n    image: redis\n", "nginx", Patch, "  a:\n    image: postgres:16\n  b:\n    image: redis\n", 0},
		{"tag prefix is not a match", "  image: repo:1\n", "repo:10", Patch, "  image: repo:1\n", 0},
		{"registry port", "  image: reg:5000/app:2\n", "reg:5000/app:2", Patch, "  image: reg:5000/app:2-patched\n", 1},
		{"two services", "  a:\n    image: x/y\n  b:\n    image: docker.io/x/y:latest\n", "x/y:latest", Patch,
			"  a:\n    image: x/y:latest-patched\n  b:\n    image: docker.io/x/y:latest-patched\n", 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, n := Retarget(tc.in, tc.from, tc.mode, "patched")
			if got != tc.want || n != tc.n {
				t.Errorf("got %q (%d), want %q (%d)", got, n, tc.want, tc.n)
			}
		})
	}
}

func TestImageLines(t *testing.T) {
	got := ImageLines("services:\n  a:\n    image: ${IMG}\n  b:\n    image: postgres:16 # db\n")
	if len(got) != 2 || got[0] != "${IMG}" || got[1] != "postgres:16 # db" {
		t.Errorf("got %q", got)
	}
}

func TestHas(t *testing.T) {
	c := "services:\n  a:\n    image: \"ghcr.io/x/a:latest-patched\"  # note\n  b:\n    image: postgres\n"
	for ref, want := range map[string]bool{
		"ghcr.io/x/a:latest-patched":        true,
		"ghcr.io/x/a:latest":                false,
		"docker.io/library/postgres:latest": true,
		"postgres:16":                       false,
	} {
		if got := Has(c, ref); got != want {
			t.Errorf("Has(%q) = %v, want %v", ref, got, want)
		}
	}
}

func TestPullingService(t *testing.T) {
	const c = `services:
  sync:
    # pull_policy: always   (a comment doesn't count)
    image: ghcr.io/x/sync:latest-patched
    environment:
      pull_policy: always
    pull_policy: "always"  # upstream's example
  web:
    image: ghcr.io/x/web:latest
    pull_policy: missing
  db:
    pull_policy: daily
    image: postgres:16
  cache:
    image: redis:7
    restart: unless-stopped
`
	for ref, want := range map[string][2]string{
		"ghcr.io/x/sync:latest-patched": {"sync", "always"},
		"ghcr.io/x/web:latest":          {"", ""},
		"docker.io/library/postgres:16": {"db", "daily"},
		"redis:7":                       {"", ""},
		"nginx":                         {"", ""},
	} {
		if s, p := PullingService(c, ref); s != want[0] || p != want[1] {
			t.Errorf("PullingService(%q) = %q, %q; want %q, %q", ref, s, p, want[0], want[1])
		}
	}
	if s, p := PullingService("services:\n  a:\n    image: x:1\n    pull_policy: every_12h\n  b:\n    pull_policy: always\n", "x:1"); s != "a" || p != "every_12h" {
		t.Errorf("every_12h: %q %q", s, p)
	}
}

func TestMove(t *testing.T) {
	in := "services:\n  a:\n    image: \"ghcr.io/atuinsh/atuin:18.29-patched\"  # pinned\n  b:\n    image: atuinsh/atuin:18.29\n"
	got, n := Move(in, "ghcr.io/atuinsh/atuin:18.29-patched", "18.30-patched")
	want := "services:\n  a:\n    image: \"ghcr.io/atuinsh/atuin:18.30-patched\"  # pinned\n  b:\n    image: atuinsh/atuin:18.29\n"
	if got != want || n != 1 {
		t.Errorf("got %q (%d)", got, n)
	}
	if got, n := Move("    image: postgres\n", "docker.io/library/postgres:latest", "19"); got != "    image: postgres:19\n" || n != 1 {
		t.Errorf("untagged: %q (%d)", got, n)
	}
	if got, n := Move("    image: reg:5000/app:2\n", "reg:5000/app:2", "3"); got != "    image: reg:5000/app:3\n" || n != 1 {
		t.Errorf("registry port: %q (%d)", got, n)
	}
}
