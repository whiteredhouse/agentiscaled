//go:build !linux && !darwin

package caller

import "errors"

var errNoProcessInfo = errors.New("no process information on this system")

func parentPID(int) (int, error) { return 0, errNoProcessInfo }

func processEnviron(int) ([]string, error) { return nil, errNoProcessInfo }
