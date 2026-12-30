package imageref

import "testing"

func TestNormalize(t *testing.T) {
	for in, want := range map[string]string{
		"nginx":                          "nginx:latest",
		"docker.io/library/nginx:1":      "nginx:1",
		"index.docker.io/advplyr/abs":    "advplyr/abs:latest",
		"ghcr.io/a/b:1.0-patched":        "ghcr.io/a/b:1.0-patched",
		"reg:5000/app":                   "reg:5000/app:latest",
		"ghcr.io/a/b@sha256:0123":        "ghcr.io/a/b@sha256:0123",
		"registry-1.docker.io/x/y:2-ls1": "x/y:2-ls1",
	} {
		if got := Normalize(in); got != want {
			t.Errorf("Normalize(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestPatchedUpstreamName(t *testing.T) {
	if got := Patched("reg:5000/app", "patched"); got != "reg:5000/app:latest-patched" {
		t.Errorf("Patched untagged = %q", got)
	}
	if got := Patched("x/y:1", "p"); got != "x/y:1-p" {
		t.Errorf("Patched = %q", got)
	}
	if got := Patched("x/y@sha256:00", "p"); got != "" {
		t.Errorf("Patched digest = %q", got)
	}
	if got := Upstream("x/y:1-patched", "patched"); got != "x/y:1" {
		t.Errorf("Upstream = %q", got)
	}
	if got := Name("ghcr.io/linuxserver/bazarr:1.6.3-ls377"); got != "bazarr" {
		t.Errorf("Name = %q", got)
	}
	if got := Repo("reg:5000/app:2"); got != "reg:5000/app" {
		t.Errorf("Repo = %q", got)
	}
	if !IsImageID("sha256:92f9a1b2c3d4e5f60718293a4b5c6d7e8f90112233445566778899aabbccddee") {
		t.Error("IsImageID")
	}
	if IsImageID("nginx:latest") {
		t.Error("IsImageID ref")
	}
}

func TestTag(t *testing.T) {
	for in, want := range map[string]string{"ghcr.io/a/b:18.29": "18.29", "nginx": "latest", "reg:5000/app": "latest", "reg:5000/app:2": "2", "x@sha256:abc": ""} {
		if got := Tag(in); got != want {
			t.Errorf("Tag(%q) = %q, want %q", in, got, want)
		}
	}
	if got := WithTag("reg:5000/app:2-patched", "3"); got != "reg:5000/app:3" {
		t.Errorf("WithTag: %q", got)
	}
}
