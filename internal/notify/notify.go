// Package notify sends run reports to ntfy (https://ntfy.sh or a self-hosted server).
package notify

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"src.erdely.in/mike/arcane-update/internal/engine"
)

// When says which runs are worth a notification.
type When string

const (
	Always   When = "always"   // every run
	Changes  When = "changes"  // something was applied, something went wrong, or an unattended run found updates
	Problems When = "problems" // warnings, failures, runs that couldn't start
)

// DefaultServer is used when only a topic is given.
const DefaultServer = "https://ntfy.sh"

// Ntfy publishes to one topic.
type Ntfy struct {
	Server, Topic  string
	Token          string // access token (tk_…), or
	User, Password string // basic auth
	When           When
	HTTP           *http.Client
}

// Config is how ntfy is configured, from flags or the environment.
type Config struct {
	Topic, Server, Token, TokenFile, User, Password, When string
}

// EnvConfig reads ARCANE_UPDATE_NTFY_{TOPIC,SERVER,TOKEN,TOKEN_FILE,USER,PASSWORD,ON}.
func EnvConfig() Config {
	g := func(k string) string { return os.Getenv("ARCANE_UPDATE_NTFY_" + k) }
	return Config{Topic: g("TOPIC"), Server: g("SERVER"), Token: g("TOKEN"), TokenFile: g("TOKEN_FILE"),
		User: g("USER"), Password: g("PASSWORD"), When: g("ON")}
}

// New returns nil (notifications off) when no topic is set. The topic may be a full
// URL (https://ntfy.example/topic), which sets the server too.
func New(c Config) (*Ntfy, error) {
	topic := strings.TrimSpace(c.Topic)
	if topic == "" {
		return nil, nil
	}
	n := &Ntfy{Server: strings.TrimSpace(c.Server), Topic: topic, Token: c.Token, User: c.User, Password: c.Password,
		When: When(strings.ToLower(strings.TrimSpace(c.When))), HTTP: &http.Client{Timeout: 15 * time.Second}}
	if strings.Contains(topic, "://") {
		u, err := url.Parse(topic)
		if err != nil || u.Host == "" || strings.Trim(u.Path, "/") == "" {
			return nil, fmt.Errorf("ntfy topic URL %q: want https://server/topic", topic)
		}
		n.Topic = strings.Trim(u.Path, "/")
		u.Path, u.RawQuery, u.Fragment = "", "", ""
		n.Server = u.String()
	}
	if n.Server == "" {
		n.Server = DefaultServer
	}
	n.Server = strings.TrimSuffix(n.Server, "/")
	if u, err := url.Parse(n.Server); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, fmt.Errorf("ntfy server %q: want an http(s) URL", n.Server)
	}
	if strings.Contains(n.Topic, "/") {
		return nil, fmt.Errorf("ntfy topic %q contains '/'", n.Topic)
	}
	if n.When == "" {
		n.When = Changes
	}
	if n.When != Always && n.When != Changes && n.When != Problems {
		return nil, fmt.Errorf("ntfy: ON must be always, changes or problems, not %q", c.When)
	}
	if c.TokenFile != "" && n.Token == "" {
		b, err := os.ReadFile(c.TokenFile)
		if err != nil {
			return nil, fmt.Errorf("ntfy token file: %w", err)
		}
		n.Token = strings.TrimSpace(string(b))
	}
	return n, nil
}

// String describes the target (no secrets).
func (n *Ntfy) String() string { return n.Server + "/" + n.Topic }

// Message is one notification.
type Message struct {
	Title    string   `json:"title,omitempty"`
	Message  string   `json:"message"`
	Priority int      `json:"priority,omitempty"` // 1–5, 3 is default
	Tags     []string `json:"tags,omitempty"`
	Click    string   `json:"click,omitempty"`
}

// Send publishes m (ntfy's JSON publishing, so titles may be any UTF-8).
func (n *Ntfy) Send(ctx context.Context, m Message) error {
	body := struct {
		Topic string `json:"topic"`
		Message
	}{n.Topic, m}
	b, err := json.Marshal(body)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, n.Server+"/", bytes.NewReader(b))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	switch {
	case n.Token != "":
		req.Header.Set("Authorization", "Bearer "+n.Token)
	case n.User != "":
		req.SetBasicAuth(n.User, n.Password)
	}
	resp, err := n.HTTP.Do(req)
	if err != nil {
		return fmt.Errorf("ntfy: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 300))
		return fmt.Errorf("ntfy: %s: %s", resp.Status, strings.TrimSpace(string(msg)))
	}
	return nil
}

// Report is what happened in a run.
type Report struct {
	Found      []engine.Candidate // updates discovery found
	Results    []engine.Result
	Applied    bool   // updates were applied (some or all)
	Unattended bool   // nobody was watching (cron, schedule): found-but-not-applied is news
	Error      string // the run couldn't get going (Arcane unreachable…)
	Cancelled  bool
	Waiting    bool   // a plan waits for someone to choose
	Click      string // link to the run, if there is a web UI
	Host       string // optional prefix for the title, e.g. which instance
	Headline   string // replaces the title made from the rest
}

// Wants says whether the report is worth sending under n.When.
func (n *Ntfy) Wants(r Report) bool {
	c := counts(r.Results)
	problems := r.Error != "" || c[engine.Warn] > 0 || c[engine.Fail] > 0
	switch n.When {
	case Always:
		return true
	case Problems:
		return problems
	default:
		return problems || c[engine.OK] > 0 || r.Cancelled && r.Applied || r.Unattended && len(r.Found) > 0
	}
}

func counts(res []engine.Result) map[engine.Status]int {
	n := map[engine.Status]int{}
	for _, r := range res {
		n[r.Status]++
	}
	return n
}

// maxBody keeps messages under ntfy's 4096-byte limit (longer ones become attachments).
const maxBody = 3800

// Build turns a report into a message.
func Build(r Report) Message {
	c := counts(r.Results)
	m := Message{Priority: 3, Click: r.Click}
	var lines []string
	switch {
	case r.Error != "":
		m.Title, m.Priority, m.Tags = "run failed", 4, []string{"x"}
		lines = append(lines, r.Error)
	case r.Waiting:
		m.Title, m.Tags = fmt.Sprintf("%d update(s) waiting for your choice", len(r.Found)), []string{"package"}
		for _, f := range r.Found {
			lines = append(lines, candLine(f))
		}
	case !r.Applied && c[engine.Warn]+c[engine.Fail] == 0:
		if len(r.Found) == 0 {
			m.Title, m.Tags = "everything is up to date", []string{"white_check_mark"}
		} else {
			m.Title, m.Tags = fmt.Sprintf("%d update(s) available, none applied", len(r.Found)), []string{"package"}
			for _, f := range r.Found {
				lines = append(lines, candLine(f))
			}
		}
	default:
		var parts []string
		for _, p := range []struct {
			st engine.Status
			s  string
		}{{engine.OK, "%d updated"}, {engine.Warn, "%d warning(s)"}, {engine.Fail, "%d failed"}} {
			if c[p.st] > 0 {
				parts = append(parts, fmt.Sprintf(p.s, c[p.st]))
			}
		}
		if len(parts) == 0 {
			parts = append(parts, "nothing changed")
		}
		m.Title = strings.Join(parts, ", ")
		switch {
		case c[engine.Fail] > 0:
			m.Priority, m.Tags = 4, []string{"x"}
		case c[engine.Warn] > 0:
			m.Tags = []string{"warning"}
		default:
			m.Tags = []string{"white_check_mark"}
		}
		icons := map[engine.Status]string{engine.OK: "✔", engine.Warn: "!", engine.Fail: "✗"}
		for _, st := range []engine.Status{engine.Fail, engine.Warn, engine.OK} { // worst first
			for _, res := range r.Results {
				if res.Status == st {
					lines = append(lines, fmt.Sprintf("%s [%s] %s: %s", icons[st], res.Agent, short(res.Target), res.Detail))
				}
			}
		}
	}
	if r.Cancelled {
		m.Title += " (cancelled)"
	}
	if r.Headline != "" {
		m.Title = r.Headline
	}
	m.Title = "arcane-update: " + m.Title
	if r.Host != "" {
		m.Title = r.Host + " " + m.Title
	}
	m.Message = clip(lines)
	return m
}

func candLine(c engine.Candidate) string {
	return fmt.Sprintf("[%s] %s (%s)", c.AgentName, short(c.Image), c.Info)
}

// short drops docker.io/ and library/ to save room.
func short(ref string) string {
	ref = strings.TrimPrefix(ref, "docker.io/")
	return strings.TrimPrefix(ref, "library/")
}

func clip(lines []string) string {
	if len(lines) == 0 {
		return "(nothing to report)"
	}
	var b strings.Builder
	for i, l := range lines {
		more := fmt.Sprintf("\n… and %d more", len(lines)-i)
		if b.Len()+len(l)+1 > maxBody-len(more) {
			b.WriteString(strings.TrimPrefix(more, map[bool]string{true: "\n"}[i == 0]))
			break
		}
		if i > 0 {
			b.WriteByte('\n')
		}
		b.WriteString(l)
	}
	return b.String()
}
