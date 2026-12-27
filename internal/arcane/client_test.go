package arcane

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

type fn func(w http.ResponseWriter, r *http.Request)

func (f fn) RoundTrip(r *http.Request) (*http.Response, error) {
	rec := httptest.NewRecorder()
	f(rec, r)
	return rec.Result(), nil
}

func client(h fn) *Client {
	c := New("http://arcane.test/api/", "key")
	c.HTTP = &http.Client{Transport: h}
	return c
}

func TestEnvelopeAndAuth(t *testing.T) {
	c := client(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-API-Key") != "key" || r.URL.Path != "/api/agents/e1/projects" || r.URL.Query().Get("limit") != "-1" {
			t.Errorf("bad request %s %v", r.URL, r.Header)
		}
		io.WriteString(w, `{"success":true,"data":[{"id":"p1","name":"media","dirName":"media"}],"pagination":{}}`)
	})
	ps, err := c.Projects(context.Background(), "e1")
	if err != nil || len(ps) != 1 || ps[0].Name != "media" {
		t.Fatalf("got %+v %v", ps, err)
	}
}

func TestErrorMessage(t *testing.T) {
	c := client(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(500)
		io.WriteString(w, `{"title":"Internal Server Error","status":500,"detail":"copa exploded"}`)
	})
	_, err := c.Patch(context.Background(), "e1", "sha256:1", PatchOptions{Suffix: "patched"})
	if err == nil || !strings.Contains(err.Error(), "HTTP 500 on POST /agents/e1/images/sha256:1/patch: copa exploded") {
		t.Fatalf("err = %v", err)
	}
}

func TestStreamError(t *testing.T) {
	c := client(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, "{\"log\":\"Container a Started\"}\n\n{\"error\":\"container x exited (0)\"}\n{\"done\":true}\n")
	})
	err := c.Deploy(context.Background(), "e1", "p1", "up", nil)
	if err == nil || err.Error() != "container x exited (0)" {
		t.Fatalf("err = %v", err)
	}
	c = client(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("action") != "redeploy" {
			t.Errorf("action = %s", r.URL.RawQuery)
		}
		io.WriteString(w, "{\"status\":\"ok\"}\n{\"done\":true}\n")
	})
	if err := c.Deploy(context.Background(), "e1", "p1", "redeploy", &DeployOptions{ForceRecreate: true}); err != nil {
		t.Fatal(err)
	}
}

func TestBearer(t *testing.T) {
	c := client(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer tok" || r.Header.Get("X-API-Key") != "" {
			t.Errorf("headers %v", r.Header)
		}
		io.WriteString(w, `{"success":true,"data":{"hasUpdate":true,"latestDigest":"sha256:ab"}}`)
	})
	c.Token = "tok"
	u, err := c.CheckUpdate(context.Background(), "e1", "nginx:1")
	if err != nil || !u.HasUpdate {
		t.Fatalf("%+v %v", u, err)
	}
}
