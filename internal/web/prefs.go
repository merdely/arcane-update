package web

import (
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"src.erdely.in/mike/arcane-update/internal/engine"
)

// The "Find updates" form remembers its last use in a cookie (per browser): the
// options, the severities, the fallback, "apply without asking", and which agents
// were unchecked (so agents added later start out checked).
const prefsCookie = "arcane-update-prefs"

// Prefs is how the "Find updates" form starts out.
type Prefs struct {
	Refresh, AutoPatch, Yes bool
	Severity                []string // checked severities
	Fallback                engine.Fallback
	Skip                    []string // IDs of unchecked agents
}

// defaultPrefs is the form before it was ever used: the server's settings, asking
// before applying anything.
func defaultPrefs(base engine.Options) Prefs {
	p := Prefs{Refresh: base.Refresh, AutoPatch: base.AutoPatch, Fallback: engine.FallbackAsk, Severity: severities}
	if base.Severity != "" {
		p.Severity = nil
		for _, s := range strings.Split(base.Severity, ",") {
			if s = strings.TrimSpace(s); slices.Contains(severities, s) {
				p.Severity = append(p.Severity, s)
			}
		}
	}
	return p
}

// Checked says whether the form shows a severity / an agent as checked.
func (p Prefs) Checked(sev string) bool     { return slices.Contains(p.Severity, sev) }
func (p Prefs) AgentChecked(id string) bool { return !slices.Contains(p.Skip, id) }

func (p Prefs) encode() string {
	v := url.Values{}
	flag := func(k string, b bool) {
		if b {
			v.Set(k, "1")
		} else {
			v.Set(k, "0")
		}
	}
	flag("refresh", p.Refresh)
	flag("autopatch", p.AutoPatch)
	flag("yes", p.Yes)
	v["severity"] = p.Severity
	v.Set("fallback", string(p.Fallback))
	v["skip"] = p.Skip
	return v.Encode()
}

// readPrefs is the form as last used in this browser; anything missing or invalid in
// the cookie keeps its default.
func readPrefs(r *http.Request, def Prefs) Prefs {
	c, err := r.Cookie(prefsCookie)
	if err != nil {
		return def
	}
	v, err := url.ParseQuery(c.Value)
	if err != nil {
		return def
	}
	p := def
	flag := func(k string, b *bool) {
		switch v.Get(k) {
		case "1":
			*b = true
		case "0":
			*b = false
		}
	}
	flag("refresh", &p.Refresh)
	flag("autopatch", &p.AutoPatch)
	flag("yes", &p.Yes)
	if _, ok := v["severity"]; ok {
		p.Severity = nil
		for _, s := range v["severity"] {
			if slices.Contains(severities, s) && !slices.Contains(p.Severity, s) {
				p.Severity = append(p.Severity, s)
			}
		}
	}
	if f := engine.Fallback(v.Get("fallback")); validFallback(f) {
		p.Fallback = f
	}
	p.Skip = nil
	for _, id := range v["skip"] {
		if id != "" && len(p.Skip) < 100 {
			p.Skip = append(p.Skip, id)
		}
	}
	return p
}

func validFallback(f engine.Fallback) bool {
	return slices.Contains([]engine.Fallback{engine.FallbackAsk, engine.FallbackAlways, engine.FallbackNever}, f)
}

func writePrefs(w http.ResponseWriter, r *http.Request, p Prefs) {
	http.SetCookie(w, &http.Cookie{
		Name: prefsCookie, Value: p.encode(), Path: "/", MaxAge: int((365 * 24 * time.Hour).Seconds()),
		HttpOnly: true, SameSite: http.SameSiteLaxMode,
		Secure: r.TLS != nil || r.Header.Get("X-Forwarded-Proto") == "https",
	})
}
