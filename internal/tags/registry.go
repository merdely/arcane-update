package tags

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"src.erdely.in/mike/arcane-update/internal/imageref"
)

// Registry lists tags with the registry HTTP API (GET /v2/<repo>/tags/list), with a
// bearer token when the registry asks for one. Credentials come from the Docker config
// file ($DOCKER_CONFIG/config.json or ~/.docker/config.json, "auths" entries); without
// any, it asks anonymously, which is enough for public images.
type Registry struct {
	HTTP *http.Client
	// Scheme is "https" unless set (tests use "http").
	Scheme string
}

// List implements Lister.
func (rg Registry) List(ctx context.Context, ref string) ([]string, error) {
	host, repo := Split(ref)
	hc := rg.HTTP
	if hc == nil {
		hc = &http.Client{Timeout: 30 * time.Second}
	}
	scheme := rg.Scheme
	if scheme == "" {
		scheme = "https"
	}
	user, pass := credentials(host)
	next := scheme + "://" + host + "/v2/" + repo + "/tags/list?n=1000"
	token := ""
	var all []string
	for page := 0; next != "" && page < 100; page++ {
		res, err := rg.get(ctx, hc, next, token, user, pass)
		if err != nil {
			return nil, err
		}
		if res.StatusCode == http.StatusUnauthorized && token == "" {
			ch := res.Header.Get("WWW-Authenticate")
			res.Body.Close()
			if token, err = fetchToken(ctx, hc, ch, repo, user, pass); err != nil {
				return nil, err
			}
			if res, err = rg.get(ctx, hc, next, token, user, pass); err != nil {
				return nil, err
			}
		}
		var body struct {
			Tags []string `json:"tags"`
		}
		err = decode(res, &body)
		if err != nil {
			return nil, err
		}
		all = append(all, body.Tags...)
		next = nextLink(next, res.Header.Get("Link"))
	}
	return all, nil
}

func (rg Registry) get(ctx context.Context, hc *http.Client, u, token, user, pass string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	switch {
	case token != "":
		req.Header.Set("Authorization", "Bearer "+token)
	case user != "":
		req.SetBasicAuth(user, pass)
	}
	return hc.Do(req)
}

func decode(res *http.Response, v any) error {
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(io.LimitReader(res.Body, 300))
		msg := strings.TrimSpace(string(b))
		if strings.HasPrefix(msg, "<") { // an HTML error page says nothing the status doesn't
			msg = ""
		}
		return fmt.Errorf("%s: %s", res.Request.URL.Host, strings.TrimSpace(res.Status+" "+msg))
	}
	return json.NewDecoder(io.LimitReader(res.Body, 32<<20)).Decode(v)
}

var challengeParam = regexp.MustCompile(`(\w+)="([^"]*)"`)

// fetchToken answers a "Bearer realm=…,service=…" challenge with a pull token.
func fetchToken(ctx context.Context, hc *http.Client, challenge, repo, user, pass string) (string, error) {
	if !strings.HasPrefix(strings.ToLower(challenge), "bearer ") {
		return "", fmt.Errorf("registry wants %q authentication; put credentials in your Docker config", strings.SplitN(challenge, " ", 2)[0])
	}
	params := map[string]string{}
	for _, m := range challengeParam.FindAllStringSubmatch(challenge, -1) {
		params[strings.ToLower(m[1])] = m[2]
	}
	realm, err := url.Parse(params["realm"])
	if err != nil || realm.Host == "" || (realm.Scheme != "https" && realm.Scheme != "http") {
		return "", fmt.Errorf("bad token realm in %q", challenge)
	}
	q := realm.Query()
	if s := params["service"]; s != "" {
		q.Set("service", s)
	}
	q.Set("scope", cmpOr(params["scope"], "repository:"+repo+":pull"))
	realm.RawQuery = q.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, realm.String(), nil)
	if err != nil {
		return "", err
	}
	if user != "" {
		req.SetBasicAuth(user, pass)
	}
	res, err := hc.Do(req)
	if err != nil {
		return "", err
	}
	var tok struct {
		Token       string `json:"token"`
		AccessToken string `json:"access_token"`
	}
	if err := decode(res, &tok); err != nil {
		return "", fmt.Errorf("token: %w", err)
	}
	if t := cmpOr(tok.Token, tok.AccessToken); t != "" {
		return t, nil
	}
	return "", errors.New("token: the registry returned none")
}

var linkNext = regexp.MustCompile(`<([^>]+)>\s*;\s*rel="?next"?`)

// nextLink resolves a Link: <…>; rel="next" header against the current URL.
func nextLink(cur, link string) string {
	m := linkNext.FindStringSubmatch(link)
	if m == nil {
		return ""
	}
	base, err := url.Parse(cur)
	if err != nil {
		return ""
	}
	n, err := base.Parse(m[1])
	if err != nil || n.Host != base.Host {
		return ""
	}
	return n.String()
}

// Split is ref's registry host (Docker Hub's API host for docker.io) and repository
// path ("library/" added for official Docker Hub images).
func Split(ref string) (host, repo string) {
	r := imageref.Repo(ref)
	host, repo = "docker.io", r
	if i := strings.Index(r, "/"); i >= 0 {
		if first := r[:i]; strings.ContainsAny(first, ".:") || first == "localhost" {
			host, repo = first, r[i+1:]
		}
	}
	if host == "docker.io" || host == "index.docker.io" || host == "registry-1.docker.io" {
		host = "registry-1.docker.io"
		if !strings.Contains(repo, "/") {
			repo = "library/" + repo
		}
	}
	return host, repo
}

// credentials looks host up in the Docker config's "auths" ("user:password" base64).
func credentials(host string) (user, pass string) {
	dir := os.Getenv("DOCKER_CONFIG")
	if dir == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", ""
		}
		dir = filepath.Join(home, ".docker")
	}
	b, err := os.ReadFile(filepath.Join(dir, "config.json"))
	if err != nil {
		return "", ""
	}
	var cfg struct {
		Auths map[string]struct {
			Auth string `json:"auth"`
		} `json:"auths"`
	}
	if json.Unmarshal(b, &cfg) != nil {
		return "", ""
	}
	keys := []string{host, "https://" + host, "https://" + host + "/v1/", "https://" + host + "/v2/"}
	if host == "registry-1.docker.io" {
		keys = append(keys, "https://index.docker.io/v1/", "index.docker.io", "docker.io")
	}
	for _, k := range keys {
		if a, ok := cfg.Auths[k]; ok && a.Auth != "" {
			raw, err := base64.StdEncoding.DecodeString(a.Auth)
			if u, p, ok := strings.Cut(string(raw), ":"); err == nil && ok {
				return u, p
			}
		}
	}
	return "", ""
}

func cmpOr(a, b string) string {
	if a != "" {
		return a
	}
	return b
}
