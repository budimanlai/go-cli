//go:build darwin || freebsd || netbsd || openbsd || dragonfly

package gocli

import (
	"errors"
	"syscall"
)

// processAlive reports whether pid names a live process (zombies included). A
// process of another user counts as alive.
func processAlive(pid int) bool {
	err := syscall.Kill(pid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}

// readProcInfo is only implemented on Linux. Elsewhere a live process in an
// unlocked PID file is never verified, so start/stop refuse to touch it and
// return a *LegacyDaemonError.
func readProcInfo(pid int) (procInfo, error) {
	return procInfo{}, errors.New("cannot verify the process on this platform")
}
