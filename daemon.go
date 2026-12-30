package gocli

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

var (
	// ErrDaemonRunning is returned by the start command when the daemon is
	// already running.
	ErrDaemonRunning = errors.New("daemon is already running")
	// ErrDaemonNotRunning is returned by the stop command when no daemon is
	// running (no PID file, or a PID file no live daemon holds).
	ErrDaemonNotRunning = errors.New("daemon is not running")
	// ErrDaemonUnsupported is returned by the start/stop commands on platforms
	// without daemon support.
	ErrDaemonUnsupported = errors.New("daemon mode is not supported on this platform")
	// ErrLegacyDaemon is wrapped by *LegacyDaemonError.
	ErrLegacyDaemon = errors.New("legacy daemon without PID file lock")
)

// LegacyDaemonError is returned by the start and stop commands when the PID
// file is not locked but names a live process that cannot be ruled out as a
// daemon started by go-cli v1.1.0 (which did not lock the PID file). Neither
// command touches such a process or its PID file.
type LegacyDaemonError struct {
	PID    int
	Reason string
}

func (e *LegacyDaemonError) Error() string {
	msg := fmt.Sprintf("legacy daemon pid %d is running without the PID file lock: "+
		"stop it with the old binary or kill it manually", e.PID)
	if e.Reason != "" {
		msg += " (" + e.Reason + ")"
	}
	return msg
}

func (e *LegacyDaemonError) Unwrap() error { return ErrLegacyDaemon }

// legacyStartSlack is how much later than the PID file's mtime a process may
// appear to have started and still be the process the file was written for.
// It absorbs clock adjustments and the coarse boot time used to compute the
// start time; a PID reused within this window is not detected as reused.
const legacyStartSlack = 5 * time.Minute

// procInfo describes a live process.
type procInfo struct {
	pid   int
	sid   int       // session ID, 0 when unknown
	argv0 string    // argv[0], empty when unknown
	exe   string    // executable path, empty when unknown
	start time.Time // start time, zero when unknown
}

// pidState classifies the PID found in a PID file that nobody holds the lock on.
type pidState int

const (
	pidNone       pidState = iota // empty or unusable content: nothing to protect
	pidDead                       // the process the file was written for is gone
	pidLegacy                     // live lock-less daemon of this binary (verified)
	pidUnverified                 // live process that may be a lock-less daemon
)

// classifyLiveProcess decides whether a live process with the PID from an
// unlocked PID file (written at `written`) is the daemon that file was
// written for.
//
// Every process ever recorded in a PID file (by the v1.1.0 start command or
// by a later daemon) called setsid, so it is a session leader (sid == pid)
// for its whole life. A process that is not a session leader, or that started
// after the file was written, got the PID by reuse, so the original daemon is
// dead; this is what keeps a foreground `run` of the same binary (for example
// under supervisor, which does not call setsid) from being signalled. A
// session leader that started in time is accepted as a lock-less daemon of
// this binary when its executable is ours or its argv[0] has the binary name
// the PID file is named after.
//
// The parent PID is deliberately not checked: an orphaned daemon is adopted
// by the nearest subreaper (systemd --user, a container init, ...), not
// always by PID 1, so ppid == 1 would reject real v1.1.0 daemons.
func classifyLiveProcess(info procInfo, written time.Time, binaryName, selfExe string) (pidState, string) {
	if info.start.IsZero() {
		return pidUnverified, "cannot read the process start time on this platform"
	}
	if info.sid == 0 {
		return pidUnverified, "cannot read the process session on this platform"
	}
	if info.sid != info.pid {
		return pidDead, "PID reused by a process that is not a session leader (not a daemon)"
	}
	if info.start.After(written.Add(legacyStartSlack)) {
		return pidDead, "PID reused by a process started after the PID file was written"
	}
	if info.exe != "" && selfExe != "" && info.exe == selfExe {
		return pidLegacy, ""
	}
	if info.argv0 != "" && filepath.Base(info.argv0) == binaryName {
		return pidLegacy, ""
	}
	return pidUnverified, fmt.Sprintf("process %q (%s) is not %s", info.argv0, info.exe, binaryName)
}

// procStat holds the fields used from /proc/<pid>/stat (Linux).
type procStat struct {
	state      string
	session    int
	startTicks uint64 // start time in clock ticks since boot
}

// parseProcStat parses the content of /proc/<pid>/stat:
// "pid (comm) state ppid pgrp session ... starttime ...". comm may contain
// spaces and parentheses, so fields are counted from the last ')'.
func parseProcStat(data []byte) (procStat, error) {
	var st procStat
	i := bytes.LastIndexByte(data, ')')
	if i < 0 {
		return st, errors.New("unexpected format")
	}
	fields := strings.Fields(string(data[i+1:]))
	// fields[0] is field 3 (state); session is field 6, starttime field 22.
	if len(fields) < 20 {
		return st, errors.New("unexpected format: too few fields")
	}
	st.state = fields[0]
	var err error
	if st.session, err = strconv.Atoi(fields[3]); err != nil {
		return st, fmt.Errorf("unexpected session: %w", err)
	}
	if st.startTicks, err = strconv.ParseUint(fields[19], 10, 64); err != nil {
		return st, fmt.Errorf("unexpected start time: %w", err)
	}
	return st, nil
}

// userHZ is the unit of the start time in /proc/<pid>/stat (USER_HZ, 100 on
// every mainstream Linux architecture).
const userHZ = 100

// procStartTime converts a start time in clock ticks since boot to a time.
// The tick length is computed first (10ms, exact): multiplying the ticks by
// time.Second first would overflow int64 after ~2.9 years of uptime.
func procStartTime(boot time.Time, ticks uint64) time.Time {
	return boot.Add(time.Duration(ticks) * (time.Second / userHZ))
}

// pidText formats a PID for messages; 0 means it could not be read.
func pidText(pid int) string {
	if pid <= 0 {
		return "pid unknown"
	}
	return "pid " + strconv.Itoa(pid)
}

// daemonEnv marks the process started by the start command. Its value is the
// file descriptor the child uses to report that it is ready.
const daemonEnv = "GOCLI_DAEMON_READY_FD"

// StartService adds a command to start a service and a command to start the service as a daemon.
//
// Parameters:
// - command: The command to start the service (runs in the foreground).
// - startCmd: The command that starts `command` as a background daemon.
// - handler: The function to handle the service command.
//
// The daemon writes its PID to <RuntimePath>/<binary>.pid and holds a lock on
// that file while it runs, so only one daemon per PID file can run, and its
// output goes to <RuntimePath>/<binary>.log. Running `command` directly (for
// example under supervisor or systemd) does not touch the PID file.
//
// StartService panics if command and startCmd are equal.
func (c *Cli) StartService(command string, startCmd string, handler CliHandler) {
	if command == startCmd {
		panic(fmt.Sprintf("gocli: StartService command and startCmd must differ (both %q)", command))
	}

	c.AddCommand(command, func(c *Cli) {
		if fd := os.Getenv(daemonEnv); fd != "" {
			_ = os.Unsetenv(daemonEnv)
			c.runDaemonChild(fd, handler)
			return
		}
		handler(c)
	})
	c.AddCommand(startCmd, func(c *Cli) {
		c.cmdErr = c.startDaemon(command, startCmd)
	})
}

// StopService adds a command to stop a running daemon service.
//
// Parameters:
// - stopCmd: The command to stop the daemon service.
//
// The stop command sends SIGTERM only to the process that holds the PID file
// lock, then waits up to CliOptions.StopTimeout for it to exit.
func (c *Cli) StopService(stopCmd string) {
	c.AddCommand(stopCmd, func(c *Cli) {
		c.cmdErr = c.stopDaemon()
	})
}

// daemonArgs builds the arguments of the daemon process from the arguments of
// the start command: every occurrence of startCmd (and command) is removed and
// command is appended last. go-args uses the last plain word as the command,
// so the child always runs `command` and can never run startCmd again.
func daemonArgs(raw []string, command, startCmd string) []string {
	args := make([]string, 0, len(raw)+1)
	for _, a := range raw {
		if a == startCmd || a == command {
			continue
		}
		args = append(args, a)
	}
	return append(args, command)
}

// parsePID parses the content of a PID file. It rejects anything that is not
// a plain positive number above 1, and the PID of the current process, so a
// corrupted file can never make the stop command signal a process group (0),
// every process (-1) or init (1).
func parsePID(data []byte) (int, error) {
	s := strings.TrimSpace(string(data))
	if s == "" {
		return 0, errors.New("empty PID file")
	}
	pid, err := strconv.Atoi(s)
	if err != nil {
		return 0, fmt.Errorf("invalid PID %q", s)
	}
	if pid <= 1 {
		return 0, fmt.Errorf("invalid PID %d", pid)
	}
	if pid == os.Getpid() {
		return 0, fmt.Errorf("PID %d is the current process", pid)
	}
	return pid, nil
}
