package main

import (
	"fmt"
	"os"

	"github.com/whiteredhouse/agentiscaled/internal/sandbox"
)

func printProfile(r *sandbox.Run) { fmt.Fprint(os.Stderr, r.Profile) }

// extraRules appends SANDBOX_SPIKE_EXTRA to the profile, to find by hand
// which rule a program is missing.
func extraRules(r *sandbox.Run) {
	if x := os.Getenv("SANDBOX_SPIKE_EXTRA"); x != "" {
		r.Cmd.Args[2] = r.Profile + x + "\n"
	}
}
