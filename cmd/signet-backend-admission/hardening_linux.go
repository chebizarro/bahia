package main

import "golang.org/x/sys/unix"

func disableCoreDumps() error {
	if err := unix.Setrlimit(unix.RLIMIT_CORE, &unix.Rlimit{Cur: 0, Max: 0}); err != nil {
		return err
	}
	// Linux piped core collectors can ignore RLIMIT_CORE. Dumpability must
	// also be disabled before generating the process-owned boot identity.
	return unix.Prctl(unix.PR_SET_DUMPABLE, 0, 0, 0, 0)
}
