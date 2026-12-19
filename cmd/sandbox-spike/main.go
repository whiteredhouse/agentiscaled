// Command sandbox-spike runs one command in the node sandbox spike
// (internal/sandbox), for trying agent CLIs by hand:
//
//	sandbox-spike -write "$PWD" -write "$HOME/.claude" -allow-host api.anthropic.com -- claude -p hi
//
// It is not part of a release.
package main

import (
	"errors"
	"flag"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"strings"

	"github.com/whiteredhouse/agentiscaled/internal/sandbox"
)

type list []string

func (l *list) String() string     { return strings.Join(*l, ",") }
func (l *list) Set(s string) error { *l = append(*l, s); return nil }

func main() {
	sandbox.Main()
	var read, write, protect, names, hosts, env list
	flag.Var(&read, "read", "path the run may read (repeatable)")
	flag.Var(&write, "write", "path the run may write (repeatable)")
	flag.Var(&protect, "protect", "path under a -write path that stays read-only; end a directory with / (repeatable)")
	flag.Var(&names, "protect-name", "path suffix refused for writing at any depth, such as .git/config (repeatable)")
	flag.Var(&hosts, "allow-host", "host the run may reach through the proxy (repeatable); none means no network")
	flag.Var(&env, "env", "NAME to pass from this environment (repeatable); PATH, HOME, TERM, LANG always pass")
	upstream := flag.String("upstream", "", "HTTP proxy the node itself must use")
	nested := flag.Bool("nested", false, "let the command start a sandbox of its own (Linux)")
	verbose := flag.Bool("v", false, "print proxy decisions and the macOS profile")
	flag.Parse()
	if flag.NArg() == 0 {
		fmt.Fprintln(os.Stderr, "usage: sandbox-spike [flags] -- command [args]")
		os.Exit(2)
	}
	dir, _ := os.Getwd()
	p := &sandbox.Policy{Read: read, Write: write, Protect: protect, ProtectNames: names, Dir: dir, Nested: *nested}
	for _, k := range append([]string{"PATH", "HOME", "TERM", "LANG"}, env...) {
		if v, ok := os.LookupEnv(k); ok {
			p.Env = append(p.Env, k+"="+v)
		}
	}
	if len(hosts) > 0 {
		p.Proxy = &sandbox.Proxy{Allow: hosts}
		if *verbose {
			p.Proxy.Log = func(s string) { fmt.Fprintln(os.Stderr, "proxy:", s) }
		}
		if *upstream != "" {
			u, err := url.Parse(*upstream)
			if err != nil {
				fmt.Fprintln(os.Stderr, err)
				os.Exit(2)
			}
			p.Proxy.Upstream = u
		}
	}
	r, err := p.Command(flag.Args()...)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	extraRules(r)
	if *verbose {
		printProfile(r)
	}
	r.Cmd.Stdin, r.Cmd.Stdout, r.Cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	err = r.Cmd.Run()
	r.Close()
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		os.Exit(ee.ExitCode())
	} else if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
