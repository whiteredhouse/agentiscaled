package sandbox

import (
	"bytes"
	"errors"
	"fmt"
	"os/exec"
	"testing"
)

// The excerpt of standard error Output keeps is what exec.Cmd.Output
// keeps, for errors of every size around its bounds.
func TestOutputKeepsAnExcerptAsExecDoes(t *testing.T) {
	for _, size := range []int{0, 10, excerptSize - 1, excerptSize, excerptSize + 1, 2 * excerptSize, 2*excerptSize + 1, 5*excerptSize + 7} {
		data := make([]byte, size)
		for i := range data {
			data[i] = byte('a' + i%23)
		}
		// exec's own excerpt, of the same bytes written in uneven pieces.
		cmd := exec.Command("/bin/sh", "-c", `cat >&2; exit 1`)
		cmd.Stdin = bytes.NewReader(data)
		_, err := cmd.Output()
		var exit *exec.ExitError
		if !errors.As(err, &exit) {
			t.Fatalf("size %d: %v", size, err)
		}
		e := &excerpt{n: excerptSize}
		for p, i := data, 1; len(p) > 0; i++ {
			k := min(len(p), i*997)
			e.Write(p[:k])
			p = p[k:]
		}
		if got := e.Bytes(); !bytes.Equal(got, exit.Stderr) {
			t.Errorf("size %d: kept %d bytes, exec %d\n%s", size, len(got), len(exit.Stderr), diffAt(got, exit.Stderr))
		}
	}
}

func diffAt(a, b []byte) string {
	for i := range min(len(a), len(b)) {
		if a[i] != b[i] {
			return fmt.Sprintf("first difference at %d", i)
		}
	}
	return "one is a prefix of the other"
}
