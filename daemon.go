package gocli

import (
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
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
)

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
