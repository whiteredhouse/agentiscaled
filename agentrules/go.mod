// The rules of an agent's definition and settings, in a module of their own:
// a program that only checks them needs none of the node's dependencies.
module github.com/whiteredhouse/agentiscaled/agentrules

go 1.26.12

require (
	github.com/BurntSushi/toml v1.5.0
	go.yaml.in/yaml/v3 v3.0.6
)
