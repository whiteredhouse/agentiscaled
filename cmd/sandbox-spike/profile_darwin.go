package main

import (
	"fmt"
	"os"

	"github.com/whiteredhouse/agentiscaled/internal/sandbox"
)

func printProfile(r *sandbox.Run) { fmt.Fprint(os.Stderr, r.Profile) }
