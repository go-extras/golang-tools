package gocommand

import (
	"os/exec"
	"sync/atomic"
)

// A commandStarter starts the supplied command, populates cmd.Process,
// and returns a function that waits for it and sets cmd.ProcessState.
// The runner retains ownership of cancellation and process-group signals.
type commandStarter func(*exec.Cmd) (func() error, error)

var starter atomic.Pointer[commandStarter]

// SetCommandStarter lets an embedding server replace the process creation
// mechanism for SDK commands. Standalone tools use the os/exec default.
func SetCommandStarter(start func(*exec.Cmd) (func() error, error)) {
	if start == nil {
		starter.Store(nil)
		return
	}
	f := commandStarter(start)
	starter.Store(&f)
}

func startCommand(cmd *exec.Cmd) (func() error, error) {
	if f := starter.Load(); f != nil {
		return (*f)(cmd)
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	return cmd.Wait, nil
}
