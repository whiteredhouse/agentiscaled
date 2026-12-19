//go:build !darwin

package main

import "github.com/whiteredhouse/agentiscaled/internal/sandbox"

func printProfile(*sandbox.Run) {}

func extraRules(*sandbox.Run) {}
