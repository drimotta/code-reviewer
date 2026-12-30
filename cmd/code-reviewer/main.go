// Command code-reviewer runs structured LLM-powered code reviews via CLI or
// stdio MCP server.
package main

import (
	"os"

	"softwares.drimotta.dev/code-reviewer/internal/cli"
)

func main() {
	if err := cli.NewRootCmd().Execute(); err != nil {
		os.Exit(1)
	}
}
