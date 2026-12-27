package web

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"slices"
	"strings"
)

// Auth trusts a forward-auth proxy (Caddy forward_auth, Traefik ForwardAuth, nginx
// auth_request in front of Authelia, Authentik, oauth2-proxy…) to authenticate users
// through OIDC and pass the result in headers. Those headers are only believed on
// connections from the proxy's addresses, and the user must be on an allow-list.
type Auth struct {
	Trusted      []netip.Prefix
	UserHeader   string // e.g. Remote-User
	GroupsHeader string // e.g. Remote-Groups (comma separated)
	Users        []string
	Groups       []string
	AnyUser      bool // any authenticated user may use it
	// NoAuth turns authentication off (for testing): every request is NoAuthUser,
	// from anywhere, and the headers are ignored.
	NoAuth     bool
	NoAuthUser string
}

// User is who is making a request.
type User struct {
	Name   string
	Groups []string
	NoAuth bool // authentication is off
}

type userKey struct{}

func userOf(r *http.Request) User {
	u, _ := r.Context().Value(userKey{}).(User)
	return u
}

// ParsePrefixes parses a comma or space separated list of CIDRs or addresses.
func ParsePrefixes(s string) ([]netip.Prefix, error) {
	var out []netip.Prefix
	for _, f := range splitList(s) {
		if !strings.Contains(f, "/") {
			a, err := netip.ParseAddr(f)
			if err != nil {
				return nil, fmt.Errorf("trusted proxy %q: %w", f, err)
			}
			out = append(out, netip.PrefixFrom(a.Unmap(), a.Unmap().BitLen()))
			continue
		}
		p, err := netip.ParsePrefix(f)
		if err != nil {
			return nil, fmt.Errorf("trusted proxy %q: %w", f, err)
		}
		out = append(out, p.Masked())
	}
	return out, nil
}

func splitList(s string) []string {
	return strings.FieldsFunc(s, func(r rune) bool { return r == ',' || r == ' ' || r == '\t' || r == '\n' })
}

// splitGroups splits a groups header: Authelia separates with commas, Authentik with
// "|"; group names may contain spaces.
func splitGroups(s string) []string {
	var out []string
	for _, g := range strings.FieldsFunc(s, func(r rune) bool { return r == ',' || r == '|' }) {
		if g = strings.TrimSpace(g); g != "" {
			out = append(out, g)
		}
	}
	return out
}

func (a Auth) trusted(remote string) bool {
	host, _, err := net.SplitHostPort(remote)
	if err != nil {
		host = remote
	}
	ip, err := netip.ParseAddr(host)
	if err != nil {
		return false
	}
	ip = ip.Unmap()
	for _, p := range a.Trusted {
		if p.Contains(ip) {
			return true
		}
	}
	return false
}

func (a Auth) allowed(u User) bool {
	if a.AnyUser || slices.Contains(a.Users, u.Name) {
		return true
	}
	for _, g := range u.Groups {
		if slices.Contains(a.Groups, g) {
			return true
		}
	}
	return false
}

// Wrap rejects requests that didn't come through the proxy or whose user isn't allowed.
func (a Auth) Wrap(next http.Handler) http.Handler {
	if a.NoAuth {
		u := User{Name: a.NoAuthUser, NoAuth: true}
		if u.Name == "" {
			u.Name = "anonymous"
		}
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), userKey{}, u)))
		})
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !a.trusted(r.RemoteAddr) {
			slog.Warn("request not from a trusted proxy", "remote", r.RemoteAddr, "path", r.URL.Path)
			http.Error(w, "forbidden: not from a trusted proxy", http.StatusForbidden)
			return
		}
		u := User{Name: strings.TrimSpace(r.Header.Get(a.UserHeader))}
		if u.Name == "" {
			http.Error(w, "unauthorized: no "+a.UserHeader+" header (is forward-auth set up?)", http.StatusUnauthorized)
			return
		}
		if a.GroupsHeader != "" {
			u.Groups = splitGroups(r.Header.Get(a.GroupsHeader))
		}
		if !a.allowed(u) {
			slog.Warn("user not allowed", "user", u.Name, "groups", u.Groups)
			http.Error(w, "forbidden: "+u.Name+" may not use arcane-update", http.StatusForbidden)
			return
		}
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), userKey{}, u)))
	})
}
