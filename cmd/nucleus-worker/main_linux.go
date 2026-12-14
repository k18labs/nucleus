//go:build linux

// nucleus-worker is a separate, minimal executable used only for isolated
// WASM execution. It accepts no command-line arguments or environment config.
package main

import (
	"os"

	"github.com/k18labs/nucleus/internal/functionworker"
)

func main() {
	switch {
	case len(os.Args) == 2 && os.Args[1] == "--launch":
		if err := functionworker.ExecWithClosedDescriptors(os.Args[0], []string{os.Args[0], "--restricted"}); err != nil {
			os.Exit(1)
		}
	case len(os.Args) == 2 && os.Args[1] == "--restricted":
		if err := functionworker.Run(os.Stdin, os.Stdout); err != nil {
			os.Exit(1)
		}
	default:
		os.Exit(1)
	}
}
