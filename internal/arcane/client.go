// Package arcane is a small client for the parts of Arcane's REST API (v3) that
// arcane-update needs. Paths and payloads follow arcane-cli v3.3.1.
package arcane

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync/atomic"
	"time"
)

// Client talks to one Arcane server. Agent-scoped calls take the agent (environment) ID.
type Client struct {
	BaseURL    string // e.g. https://arcane.example.com (no /api)
	APIKey     string
	Token      string // bearer token, used instead of APIKey when set
	AuthHeader string // header for APIKey; default X-API-Key
	HTTP       *http.Client
	DebugDir   string // when set, every response body is saved here

	debugSeq atomic.Int64
}

// New returns a client with sane defaults. baseURL may end in /api.
func New(baseURL, apiKey string) *Client {
	u := strings.TrimSuffix(strings.TrimSuffix(baseURL, "/"), "/api")
	return &Client{BaseURL: u, APIKey: apiKey, AuthHeader: "X-API-Key", HTTP: &http.Client{}}
}

// APIError is a non-2xx answer from Arcane.
type APIError struct {
	Status  int
	Method  string
	Path    string
	Message string
}

func (e *APIError) Error() string {
	return fmt.Sprintf("HTTP %d on %s %s: %s", e.Status, e.Method, e.Path, e.Message)
}

// IsNotFound reports whether err is an HTTP 404 from Arcane.
func IsNotFound(err error) bool {
	var ae *APIError
	return errors.As(err, &ae) && ae.Status == http.StatusNotFound
}

func (c *Client) request(ctx context.Context, method, path string, body any) (*http.Response, error) {
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.BaseURL+"/api"+path, rd)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if c.Token != "" {
		req.Header.Set("Authorization", "Bearer "+c.Token)
	} else {
		h := c.AuthHeader
		if h == "" {
			h = "X-API-Key"
		}
		req.Header.Set(h, c.APIKey)
	}
	hc := c.HTTP
	if hc == nil {
		hc = http.DefaultClient
	}
	resp, err := hc.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= 400 {
		defer resp.Body.Close()
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		c.debug(method, path, b)
		return nil, &APIError{Status: resp.StatusCode, Method: method, Path: path, Message: errorMessage(b)}
	}
	return resp, nil
}

// errorMessage pulls a readable message out of an Arcane/Huma error body.
func errorMessage(b []byte) string {
	var e struct {
		Detail  string `json:"detail"`
		Message string `json:"message"`
		Error   string `json:"error"`
		Title   string `json:"title"`
	}
	if json.Unmarshal(b, &e) == nil {
		for _, s := range []string{e.Detail, e.Message, e.Error, e.Title} {
			if s != "" {
				return s
			}
		}
	}
	s := strings.TrimSpace(string(b))
	if len(s) > 300 {
		s = s[:300]
	}
	return s
}

// do sends a request and decodes the response into out. Arcane wraps most answers in
// {"success":…, "data":…}; the envelope is removed when present.
func (c *Client) do(ctx context.Context, method, path string, body, out any) error {
	resp, err := c.request(ctx, method, path, body)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		return err
	}
	c.debug(method, path, b)
	if out == nil || len(bytes.TrimSpace(b)) == 0 {
		return nil
	}
	var env struct {
		Data    json.RawMessage `json:"data"`
		Success *bool           `json:"success"`
	}
	if json.Unmarshal(b, &env) == nil && len(env.Data) > 0 && (env.Success != nil || !hasKey(b, "id")) {
		b = env.Data
	}
	if err := json.Unmarshal(b, out); err != nil {
		return fmt.Errorf("decoding %s %s: %w", method, path, err)
	}
	return nil
}

func hasKey(b []byte, k string) bool {
	var m map[string]json.RawMessage
	if json.Unmarshal(b, &m) != nil {
		return false
	}
	_, ok := m[k]
	return ok
}

// stream sends a request whose answer is a stream of JSON frames (image pulls,
// compose deploys) and returns the first error frame, if any.
func (c *Client) stream(ctx context.Context, method, path string, body any, onLog func(string)) error {
	resp, err := c.request(ctx, method, path, body)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	var log bytes.Buffer
	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(make([]byte, 0, 64<<10), 4<<20)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		line = strings.TrimPrefix(line, "data:") // tolerate SSE framing
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if c.DebugDir != "" {
			log.WriteString(line + "\n")
		}
		var f struct {
			Error  string `json:"error"`
			Log    string `json:"log"`
			Status string `json:"status"`
			Done   bool   `json:"done"`
		}
		if json.Unmarshal([]byte(line), &f) != nil {
			continue
		}
		if f.Error != "" {
			c.debug(method, path, log.Bytes())
			return errors.New(f.Error)
		}
		if onLog != nil && f.Log != "" {
			onLog(f.Log)
		}
		if f.Done {
			break
		}
	}
	c.debug(method, path, log.Bytes())
	return sc.Err()
}

var unsafeChars = regexp.MustCompile(`[^A-Za-z0-9._-]+`)

func (c *Client) debug(method, path string, b []byte) {
	if c.DebugDir == "" {
		return
	}
	name := fmt.Sprintf("%d-%04d-%s", time.Now().UnixNano(), c.debugSeq.Add(1), unsafeChars.ReplaceAllString(method+" "+path, "_"))
	if len(name) > 120 {
		name = name[:120]
	}
	_ = os.WriteFile(filepath.Join(c.DebugDir, name+".json"), b, 0o600)
}
