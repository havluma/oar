// Command oar runs the oar, a small coding agent, from a shell: one turn with a prompt, or a
// short chat, in a folder, with the tools you allow (oar --help; the command is package cli).
package main

import (
	"os"

	"github.com/havluma/oar/cli"
)

func main() { os.Exit(cli.Main()) }
