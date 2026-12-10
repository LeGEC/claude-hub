// Command claude-hub is a local orchestrator for Claude Code sessions.
package main

import (
	"os"

	"claude-hub/internal/cli"
)

func main() { os.Exit(cli.Main(os.Args[1:])) }
