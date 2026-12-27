// Command arcane-update finds image updates across every Arcane agent, lets you skip
// any, then applies the rest — patching images with fixable OS vulnerabilities with
// Copacetic. See README.md.
package main

import (
	"os"

	"src.erdely.in/mike/arcane-update/internal/cli"
)

func main() { os.Exit(cli.Run(os.Args[1:])) }
