package notify

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"src.erdely.in/mike/arcane-update/internal/engine"
)

type rt func(*http.Request) *http.Response

func (f rt) RoundTrip(r *http.Request) (*http.Response, error) { return f(r), nil }

func TestNew(t *testing.T) {
	if n, err := New(Config{}); n != nil || err != nil {
		t.Fatal("no topic should mean no notifier")
	}
	n, err := New(Config{Topic: "arcane"})
	if err != nil || n.String() != "https://ntfy.sh/arcane" || n.When != Changes {
		t.Fatalf("%v %v", n, err)
	}
	n, err = New(Config{Topic: "https://ntfy.example/arcane-updates/", When: "Problems"})
	if err != nil || n.Server != "https://ntfy.example" || n.Topic != "arcane-updates" || n.When != Problems {
		t.Fatalf("%+v %v", n, err)
	}
	n, err = New(Config{Topic: "a", Server: "https://ntfy.example/"})
	if err != nil || n.String() != "https://ntfy.example/a" {
		t.Fatalf("%v %v", n, err)
	}
	tf := filepath.Join(t.TempDir(), "tok")
	os.WriteFile(tf, []byte("tk_file\n"), 0o600)
	if n, err = New(Config{Topic: "a", TokenFile: tf}); err != nil || n.Token != "tk_file" {
		t.Fatalf("token file: %v %v", n, err)
	}
	for _, bad := range []Config{{Topic: "a", When: "sometimes"}, {Topic: "a", Server: "ftp://x"}, {Topic: "a/b"},
		{Topic: "https://ntfy.example/"}, {Topic: "a", TokenFile: "/nonexistent"}} {
		if _, err := New(bad); err == nil {
			t.Errorf("accepted %+v", bad)
		}
	}
}

func TestSend(t *testing.T) {
	var got map[string]any
	var auth, path string
	n, _ := New(Config{Topic: "https://ntfy.example/arcane", Token: "tk_x"})
	n.HTTP = &http.Client{Transport: rt(func(r *http.Request) *http.Response {
		path, auth = r.URL.String(), r.Header.Get("Authorization")
		_ = json.NewDecoder(r.Body).Decode(&got)
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader("{}")), Header: http.Header{}}
	})}
	err := n.Send(context.Background(), Message{Title: "arcane-update: 1 updated ✔", Message: "hi", Priority: 4, Tags: []string{"x"}, Click: "https://u/runs/1"})
	if err != nil {
		t.Fatal(err)
	}
	if path != "https://ntfy.example/" || auth != "Bearer tk_x" || got["topic"] != "arcane" || got["title"] != "arcane-update: 1 updated ✔" ||
		got["priority"] != 4.0 || got["click"] != "https://u/runs/1" {
		t.Fatalf("%s %s %v", path, auth, got)
	}

	n, _ = New(Config{Topic: "a", User: "u", Password: "p"})
	n.HTTP = &http.Client{Transport: rt(func(r *http.Request) *http.Response {
		if u, p, ok := r.BasicAuth(); !ok || u != "u" || p != "p" {
			t.Errorf("basic auth %v", r.Header)
		}
		return &http.Response{StatusCode: 403, Body: io.NopCloser(strings.NewReader(`{"error":"forbidden"}`)), Header: http.Header{}}
	})}
	if err := n.Send(context.Background(), Message{Message: "x"}); err == nil || !strings.Contains(err.Error(), "forbidden") {
		t.Fatalf("error %v", err)
	}
}

var (
	cand = engine.Candidate{AgentName: "jupiter", Image: "docker.io/advplyr/audiobookshelf:latest", Info: "2.38.0 → 2.39.0"}
	ok   = engine.Result{Status: engine.OK, Agent: "jupiter", Target: "docker.io/advplyr/audiobookshelf:latest", Detail: "updated"}
	fail = engine.Result{Status: engine.Fail, Agent: "earth", Target: "ghcr.io/x/y:1", Detail: "patch failed"}
	skip = engine.Result{Status: engine.Skip, Agent: "earth", Target: "z", Detail: "current"}
)

func TestWants(t *testing.T) {
	ch, _ := New(Config{Topic: "a"})
	pr, _ := New(Config{Topic: "a", When: "problems"})
	al, _ := New(Config{Topic: "a", When: "always"})
	for _, tc := range []struct {
		name         string
		r            Report
		changes, pro bool
	}{
		{"up to date", Report{Results: []engine.Result{skip}}, false, false},
		{"applied", Report{Found: []engine.Candidate{cand}, Results: []engine.Result{ok}, Applied: true}, true, false},
		{"failure", Report{Results: []engine.Result{ok, fail}, Applied: true}, true, true},
		{"found, someone watching", Report{Found: []engine.Candidate{cand}}, false, false},
		{"found, unattended", Report{Found: []engine.Candidate{cand}, Unattended: true}, true, false},
		{"could not start", Report{Error: "could not list agents"}, true, true},
	} {
		if got := ch.Wants(tc.r); got != tc.changes {
			t.Errorf("%s: changes=%v", tc.name, got)
		}
		if got := pr.Wants(tc.r); got != tc.pro {
			t.Errorf("%s: problems=%v", tc.name, got)
		}
		if !al.Wants(tc.r) {
			t.Errorf("%s: always", tc.name)
		}
	}
}

func TestBuild(t *testing.T) {
	m := Build(Report{Results: []engine.Result{ok, skip, fail}, Applied: true, Click: "https://x/runs/1"})
	if m.Title != "arcane-update: 1 updated, 1 failed" || m.Priority != 4 || m.Click != "https://x/runs/1" {
		t.Fatalf("%+v", m)
	}
	if m.Message != "✗ [earth] ghcr.io/x/y:1: patch failed\n✔ [jupiter] advplyr/audiobookshelf:latest: updated" {
		t.Fatalf("body %q", m.Message)
	}
	m = Build(Report{Found: []engine.Candidate{cand}, Waiting: true})
	if m.Title != "arcane-update: 1 update(s) waiting for your choice" || !strings.Contains(m.Message, "2.38.0 → 2.39.0") {
		t.Fatalf("%+v", m)
	}
	if m = Build(Report{Results: []engine.Result{skip}}); m.Title != "arcane-update: everything is up to date" {
		t.Fatalf("%+v", m)
	}
	if m = Build(Report{Error: "boom", Host: "[earth]"}); m.Title != "[earth] arcane-update: run failed" || m.Message != "boom" {
		t.Fatalf("%+v", m)
	}
	if m = Build(Report{Results: []engine.Result{ok}, Applied: true, Cancelled: true}); !strings.HasSuffix(m.Title, "(cancelled)") {
		t.Fatalf("%+v", m)
	}

	var many []engine.Result
	for range 200 {
		many = append(many, ok)
	}
	m = Build(Report{Results: many, Applied: true})
	if len(m.Message) > maxBody || !strings.Contains(m.Message, "\n… and ") {
		t.Fatalf("long body: %d bytes, tail %q", len(m.Message), m.Message[len(m.Message)-30:])
	}
}
