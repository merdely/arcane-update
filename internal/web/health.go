package web

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"os"
	"time"
)

// Healthcheck is "arcane-update healthcheck [URL]": it GETs /healthz on the local
// server (from ARCANE_UPDATE_LISTEN, default :8080) and exits 0 if it answers. It is
// for container health checks, as the image has no curl or wget.
func Healthcheck(args []string) int {
	url := ""
	if len(args) > 0 {
		url = args[0]
	} else {
		url = healthURL(env("LISTEN", ":8080"))
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		fmt.Fprintln(os.Stderr, url+": "+resp.Status)
		return 1
	}
	return 0
}

// healthURL is the /healthz URL of a server listening on addr.
func healthURL(addr string) string {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		host, port = "", "8080"
	}
	if host == "" || host == "0.0.0.0" || host == "::" {
		host = "127.0.0.1"
	}
	return "http://" + net.JoinHostPort(host, port) + "/healthz"
}
