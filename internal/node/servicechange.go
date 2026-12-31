package node

import (
	"errors"
	"fmt"
	"io"
)

// serviceChange is the node's background service while a command changes the
// settings with it stopped: the part that withRestart and withUp share as
// settingsServers. No service runs while its settings change, and none is
// left running with others than those saved (rule I7).
type serviceChange struct {
	dataDir string
	out     io.Writer
	svc     service // nil where there is none
	exe     string  // what the service runs (cli.StableExecutable)
	// running says that the service ran before the change, and runs again if
	// it is taken back.
	running bool
}

func (s *serviceChange) start(with settings) error {
	return s.svc.start(serviceSpec{exe: s.exe, dataDir: s.dataDir, path: with.Path})
}

// stop stops the service before the settings change.
func (s *serviceChange) stop(c *settingsChange) error {
	// One that would not run the node again is left as it is.
	if s.svc.installed() {
		if err := s.svc.ready(s.dataDir); err != nil {
			return err
		}
	}
	if err := s.svc.stop(); err != nil {
		// It may have stopped all the same.
		return s.startAgain(c, fmt.Errorf("stop the background service: %w", err))
	}
	return nil
}

// startAgain starts the service again, if it ran, with the settings as they
// were, for a change that failed for err, and gives the error to report.
func (s *serviceChange) startAgain(c *settingsChange, err error) error {
	if !s.running {
		return err
	}
	if serr := s.start(c.before); serr != nil {
		return errors.Join(err, fmt.Errorf("start the previous background service: %w", serr))
	}
	fmt.Fprintln(s.out, "Restored the previous background service and settings.")
	return err
}

// serve starts the service with the change.
func (s *serviceChange) serve(c *settingsChange) error {
	err := s.start(c.after)
	if err == nil {
		return nil
	}
	// The service may run all the same, or the system may try its start
	// again: not while the settings are put back.
	err = fmt.Errorf("restart the background service: %w", err)
	if serr := s.svc.stop(); serr != nil {
		return &standsError{errors.Join(err, fmt.Errorf("stop it again: %w", serr),
			errors.New("The change is saved, since the node may already run with it: 'agentiscaled status' says whether it runs"))}
	}
	return err
}

// takeBack starts the service again, if it ran, with the settings as they
// were. With settings that still have the change it stays stopped.
func (s *serviceChange) takeBack(c *settingsChange, err, stuck error) error {
	if stuck != nil {
		err = errors.Join(err, stuck)
		if s.running {
			err = errors.Join(err, errors.New("the previous background service was not restarted, since its settings still have the change"))
		}
		return err
	}
	return fmt.Errorf("%w\nThe settings are as they were.", s.startAgain(c, err))
}
