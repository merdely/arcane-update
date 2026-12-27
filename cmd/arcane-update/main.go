// Command arcane-update finds image updates across every Arcane agent, lets you skip
// any, then applies the rest — patching images with fixable OS vulnerabilities with
// Copacetic. "arcane-update serve" does the same from a web UI. See README.md.
package main

import (
	"os"
	_ "time/tzdata" // TZ works in images without zoneinfo

	"src.erdely.in/mike/arcane-update/internal/cli"
	"src.erdely.in/mike/arcane-update/internal/web"
)

func main() {
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "serve":
			os.Exit(web.Main(os.Args[2:]))
		case "healthcheck":
			os.Exit(web.Healthcheck(os.Args[2:]))
		}
	}
	os.Exit(cli.Run(os.Args[1:]))
}
