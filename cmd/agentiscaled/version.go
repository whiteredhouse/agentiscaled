package main

import "github.com/whiteredhouse/agentiscaled/internal/cli"

// version and commit are set by the release build with
// -ldflags "-X main.version=... -X main.commit=...".
var (
	version = "dev"
	commit  = ""
)

func versionString() string { return cli.VersionString("agentiscaled", version, commit) }
