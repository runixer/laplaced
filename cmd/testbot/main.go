// Command testbot provides standalone CLI for autonomous bot testing.
//
// Usage:
//
//	./testbot send "My name is Alice" \
//	  --check-response "Alice" \
//	  --output json
package main

import (
	"os"

	"github.com/runixer/laplaced/internal/calc"
)

func main() {
	// Must come first: the calculate tool re-executes this binary as its
	// sandboxed worker (see cmd/bot/main.go).
	calc.RunWorkerIfRequested()
	if err := rootCmd.Execute(); err != nil {
		// Cobra already printed the error
		// Exit with non-zero status
		os.Exit(1)
	}
}
