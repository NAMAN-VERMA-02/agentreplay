// fakemcp is the file-search MCP server the demo and benchmark record against.
package main

import (
	"flag"
	"fmt"
	"os"

	"github.com/NAMAN-VERMA-02/agentreplay/internal/fake/mcpserver"
)

func main() {
	old := flag.Bool("old", false, "speak only the MCP versions before 2026-07-28")
	flag.Parse()
	if err := mcpserver.Serve(os.Stdin, os.Stdout, *old); err != nil {
		fmt.Fprintln(os.Stderr, "fakemcp:", err)
		os.Exit(1)
	}
}
