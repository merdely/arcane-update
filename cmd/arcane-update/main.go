// Command arcane-update finds image updates across every Arcane agent, lets you skip
// any, then applies the rest — patching images with fixable OS vulnerabilities with
// Copacetic. "arcane-update serve" does the same from a web UI. See README.md.
package main

import (
	"os"

	"src.erdely.in/mike/arcane-update/internal/cli"
	"src.erdely.in/mike/arcane-update/internal/web"
)

func main() {
	if len(os.Args) > 1 && os.Args[1] == "serve" {
		os.Exit(web.Main(os.Args[2:]))
	}
	os.Exit(cli.Run(os.Args[1:]))
}
