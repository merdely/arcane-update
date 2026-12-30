package tags

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

type serve struct{ h http.Handler }

func (s serve) RoundTrip(r *http.Request) (*http.Response, error) {
	rec := httptest.NewRecorder()
	s.h.ServeHTTP(rec, r)
	res := rec.Result()
	res.Request = r
	return res, nil
}

// fakeRegistry: ghcr-style token auth, two pages of tags.
func fakeRegistry(t *testing.T, wantBasic string) *http.Client {
	mux := http.NewServeMux()
	mux.HandleFunc("auth.test/token", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("scope") != "repository:atuinsh/atuin:pull" || r.URL.Query().Get("service") != "reg.test" {
			t.Errorf("token query: %s", r.URL.RawQuery)
		}
		if u, p, _ := r.BasicAuth(); wantBasic != "" && u+":"+p != wantBasic {
			t.Errorf("token basic auth: %q", u+":"+p)
		}
		_ = json.NewEncoder(w).Encode(map[string]string{"token": "tok"})
	})
	mux.HandleFunc("reg.test/v2/atuinsh/atuin/tags/list", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer tok" {
			w.Header().Set("WWW-Authenticate", `Bearer realm="http://auth.test/token",service="reg.test",scope="repository:atuinsh/atuin:pull"`)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if r.URL.Query().Get("last") == "" {
			w.Header().Set("Link", `</v2/atuinsh/atuin/tags/list?n=1000&last=18.29>; rel="next"`)
			_ = json.NewEncoder(w).Encode(map[string]any{"tags": []string{"18.28", "18.29"}})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"tags": []string{"18.30", "18.30.1", "19.0", "latest", "18.31-beta"}})
	})
	return &http.Client{Transport: serve{mux}}
}

func TestRegistryList(t *testing.T) {
	t.Setenv("DOCKER_CONFIG", t.TempDir())
	rg := Registry{HTTP: fakeRegistry(t, ""), Scheme: "http"}
	got, err := rg.List(context.Background(), "reg.test/atuinsh/atuin:18.29-patched")
	if err != nil || !slices.Equal(got, []string{"18.28", "18.29", "18.30", "18.30.1", "19.0", "latest", "18.31-beta"}) {
		t.Fatalf("%q %v", got, err)
	}

	dir := t.TempDir()
	cfg := `{"auths":{"reg.test":{"auth":"` + base64.StdEncoding.EncodeToString([]byte("mike:s3cret")) + `"}}}`
	os.WriteFile(filepath.Join(dir, "config.json"), []byte(cfg), 0o600)
	t.Setenv("DOCKER_CONFIG", dir)
	rg.HTTP = fakeRegistry(t, "mike:s3cret")
	if _, err := rg.List(context.Background(), "reg.test/atuinsh/atuin:18.29"); err != nil {
		t.Fatal(err)
	}
}

func TestSplit(t *testing.T) {
	for in, want := range map[string]string{
		"postgres:19":                       "registry-1.docker.io library/postgres",
		"docker.io/advplyr/audiobookshelf":  "registry-1.docker.io advplyr/audiobookshelf",
		"ghcr.io/atuinsh/atuin:18.29":       "ghcr.io atuinsh/atuin",
		"codeberg.org/forgejo/forgejo:17":   "codeberg.org forgejo/forgejo",
		"localhost:5000/app:1":              "localhost:5000 app",
		"lscr.io/linuxserver/bazarr:latest": "lscr.io linuxserver/bazarr",
	} {
		if h, r := Split(in); h+" "+r != want {
			t.Errorf("Split(%q) = %s %s, want %s", in, h, r, want)
		}
	}
}

func TestNewer(t *testing.T) {
	list := func(_ context.Context, ref string) ([]string, error) {
		return []string{"18.28", "18.29", "18.30", "18.30.1", "19.0", "latest", "18.31-beta", "v18.40"}, nil
	}
	tag := map[string]string{LabelStrategy: "tag"}
	for _, tc := range []struct {
		ref    string
		labels map[string]string
		want   string
	}{
		{"ghcr.io/atuinsh/atuin:18.29", tag, "v18.40"}, // same precision and major; a v prefix is fine
		{"ghcr.io/atuinsh/atuin:18.29", map[string]string{LabelStrategy: "tag", LabelConstraint: "<18.35"}, "18.30"},
		{"ghcr.io/atuinsh/atuin:v18.40", tag, ""},  // already newest
		{"ghcr.io/atuinsh/atuin:18.30.1", tag, ""}, // no newer 3-part tag
		{"ghcr.io/atuinsh/atuin:18.29", map[string]string{LabelConstraint: ">=19"}, "19.0"},
	} {
		got, err := Newer(context.Background(), list, tc.ref, tc.labels)
		if err != nil || got != tc.want {
			t.Errorf("Newer(%s, %v) = %q, %v; want %q", tc.ref, tc.labels, got, err, tc.want)
		}
	}
	if _, err := Newer(context.Background(), list, "x/y:18.29", map[string]string{LabelStrategy: "tag", LabelConstraint: "not semver"}); err == nil || !strings.Contains(err.Error(), "invalid updater labels") {
		t.Errorf("bad constraint: %v", err)
	}
	// auto follows only full versions; partial ones and moving tags keep digest checks
	for ref, want := range map[string]bool{"x/y:1.2.3": true, "x/y:18.29": false, "x/y:latest": false} {
		if got, err := Follows(ref, map[string]string{LabelStrategy: "auto"}); err != nil || got != want {
			t.Errorf("Follows(%s, auto) = %v %v, want %v", ref, got, err, want)
		}
	}
	if ok, _ := Follows("x/y:18.29", tag); !ok {
		t.Error("strategy tag doesn't follow")
	}
	if ok, _ := Follows("x/y:18.29", nil); ok {
		t.Error("no labels follows")
	}
}
