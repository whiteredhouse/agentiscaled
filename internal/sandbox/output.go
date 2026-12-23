package sandbox

import (
	"bytes"
	"errors"
	"os/exec"
	"strconv"
)

// Output runs cmd, a command the run gave, started with Start, and gives
// its standard output, as exec.Cmd.Output does: where cmd has no Stderr,
// an *exec.ExitError carries an excerpt of it, at most the first and the
// last excerptSize bytes.
func (r *Run) Output(cmd *exec.Cmd) ([]byte, error) {
	if cmd.Stdout != nil {
		return nil, errors.New("sandbox: Stdout already set")
	}
	var stdout bytes.Buffer
	cmd.Stdout = &stdout
	var stderr *excerpt
	if cmd.Stderr == nil {
		stderr = &excerpt{n: excerptSize}
		cmd.Stderr = stderr
	}
	err := r.run(cmd)
	var exit *exec.ExitError
	if stderr != nil && errors.As(err, &exit) {
		exit.Stderr = stderr.Bytes()
	}
	return stdout.Bytes(), err
}

// CombinedOutput runs cmd as Output does, and gives its standard output
// and standard error together, as exec.Cmd.CombinedOutput does.
func (r *Run) CombinedOutput(cmd *exec.Cmd) ([]byte, error) {
	if cmd.Stdout != nil || cmd.Stderr != nil {
		return nil, errors.New("sandbox: Stdout or Stderr already set")
	}
	var b bytes.Buffer
	cmd.Stdout, cmd.Stderr = &b, &b
	err := r.run(cmd)
	return b.Bytes(), err
}

// run starts cmd with Start and waits for it.
func (r *Run) run(cmd *exec.Cmd) error {
	if err := r.Start(cmd, nil); err != nil {
		return err
	}
	return cmd.Wait()
}

// excerptSize is how much of each end of standard error Output keeps, as
// exec.Cmd.Output does.
const excerptSize = 32 << 10

// excerpt keeps the first and the last n bytes written to it, and how
// many it dropped between them.
type excerpt struct {
	n       int
	prefix  []byte
	suffix  []byte // a ring once full, starting at at
	at      int
	skipped int64
}

func (e *excerpt) Write(p []byte) (int, error) {
	written := len(p)
	p = e.fill(&e.prefix, p)
	// Only the last n bytes of what is left can end in the suffix.
	if over := len(p) - e.n; over > 0 {
		p = p[over:]
		e.skipped += int64(over)
	}
	p = e.fill(&e.suffix, p)
	for len(p) > 0 { // the suffix is full: overwrite its oldest bytes
		k := copy(e.suffix[e.at:], p)
		p = p[k:]
		e.skipped += int64(k)
		e.at = (e.at + k) % e.n
	}
	return written, nil
}

// fill appends to *dst what of p fits in n bytes, and gives the rest.
func (e *excerpt) fill(dst *[]byte, p []byte) []byte {
	if room := e.n - len(*dst); room > 0 {
		k := min(room, len(p))
		*dst = append(*dst, p[:k]...)
		p = p[k:]
	}
	return p
}

// Bytes gives what it kept, with a line saying how much it dropped.
func (e *excerpt) Bytes() []byte {
	var b bytes.Buffer
	b.Write(e.prefix)
	if e.skipped > 0 {
		b.WriteString("\n... omitting " + strconv.FormatInt(e.skipped, 10) + " bytes ...\n")
	}
	b.Write(e.suffix[e.at:])
	b.Write(e.suffix[:e.at])
	return b.Bytes()
}
