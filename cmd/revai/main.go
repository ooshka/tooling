// Command revai is the local PR review store shared by a developer and an AI agent.
package main

import (
	"os"

	"revai/internal/cli"
)

func main() {
	os.Exit(cli.Main(os.Args[1:], cli.OSEnv()))
}
