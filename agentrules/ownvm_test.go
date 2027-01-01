package agentrules

import (
	"errors"
	"testing"
)

func TestCheckOwnVM(t *testing.T) {
	for name, c := range map[string]struct {
		goos string
		a    OwnVMAgent
		want error
	}{
		"claude":                   {"linux", OwnVMAgent{Runtime: "claude", OwnConfig: true}, nil},
		"the owner's settings":     {"linux", OwnVMAgent{Runtime: "claude"}, ErrOwnVMOwnerConfig},
		"claude over ACP":          {"linux", OwnVMAgent{Runtime: "claude", ACP: true, OwnConfig: true}, ErrOwnVMACP},
		"an ACP agent":             {"linux", OwnVMAgent{Runtime: "acp", OwnConfig: true}, ErrOwnVMACP},
		"codex":                    {"linux", OwnVMAgent{Runtime: "codex", OwnConfig: true}, ErrOwnVMRuntime},
		"an unknown runtime":       {"linux", OwnVMAgent{Runtime: "other", OwnConfig: true}, ErrOwnVMRuntime},
		"no runtime":               {"linux", OwnVMAgent{OwnConfig: true}, ErrOwnVMRuntime},
		"claude on another system": {"darwin", OwnVMAgent{Runtime: "claude", OwnConfig: true}, ErrOwnVMRuntime},
	} {
		if err := CheckOwnVM(c.goos, c.a); !errors.Is(err, c.want) {
			t.Errorf("%s: got %v, want %v", name, err, c.want)
		}
	}
}
