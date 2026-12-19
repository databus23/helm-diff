package cmd

import "errors"

// Error is a command error whose Code is the exit status that main
// reports. --detailed-exitcode uses it to exit with 2 when a change is
// seen; any other error exits with 1.
type Error struct {
	error
	Code int
}

// detailedExitCodeError returns the Error that --detailed-exitcode turns a
// seen change into, so that the command exits with code 2. It returns nil
// when the flag is off or when nothing changed.
func detailedExitCodeError(enabled, seenAnyChanges bool) error {
	if !enabled || !seenAnyChanges {
		return nil
	}
	return Error{
		error: errors.New("identified at least one change, exiting with non-zero exit code (detailed-exitcode parameter enabled)"),
		Code:  2,
	}
}
