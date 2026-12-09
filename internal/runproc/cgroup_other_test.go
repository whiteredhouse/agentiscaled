//go:build !linux

package runproc

import "errors"

func moveIntoSubcgroup() error { return errors.ErrUnsupported }
