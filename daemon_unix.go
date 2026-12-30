//go:build darwin || linux || freebsd || netbsd || openbsd || dragonfly

package gocli

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// daemonStartTimeout is how long the start command waits for the daemon to
// report that it holds the PID file lock.
var daemonStartTimeout = 10 * time.Second

// errLocked means another open file holds the PID file lock.
var errLocked = errors.New("pid file is locked")

// openPIDLock opens the PID file and takes an exclusive, non-blocking flock on
// it. It returns errLocked when a running daemon holds the lock. The lock is
// released when the file is closed or the process exits, so a crashed daemon
// never leaves a lock behind.
func openPIDLock(path string, create bool) (*os.File, error) {
	flags := os.O_RDWR | syscall.O_NOFOLLOW
	if create {
		flags |= os.O_CREATE
	}
	f, err := os.OpenFile(path, flags, 0o640)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, errLocked
		}
		return nil, fmt.Errorf("failed to lock %s: %w", path, err)
	}
	return f, nil
}

// readLockedPID reads the PID written by the daemon that holds the lock. The
// daemon writes it right after taking the lock, so an empty file is retried
// briefly.
func readLockedPID(path string) (int, error) {
	var lastErr error
	for i := 0; i < 20; i++ {
		data, err := os.ReadFile(path)
		if err != nil {
			return 0, err
		}
		pid, err := parsePID(data)
		if err == nil {
			return pid, nil
		}
		lastErr = err
		if strings.TrimSpace(string(data)) != "" {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	return 0, lastErr
}

// pidFileLocked reports whether a daemon currently holds the PID file lock.
func pidFileLocked(path string) (bool, error) {
	f, err := openPIDLock(path, false)
	switch {
	case err == nil:
		_ = f.Close()
		return false, nil
	case errors.Is(err, fs.ErrNotExist):
		return false, nil
	case errors.Is(err, errLocked):
		return true, nil
	default:
		return false, err
	}
}

// daemonStatus reports whether a daemon holds the PID file lock, and its PID.
func (c *Cli) daemonStatus() (int, bool, error) {
	locked, err := pidFileLocked(c.pidFile)
	if err != nil || !locked {
		return 0, false, err
	}
	pid, _ := readLockedPID(c.pidFile)
	return pid, true, nil
}

// pidLock is the PID file lock held by the daemon for its whole life.
type pidLock struct{ f *os.File }

// acquireDaemonLock locks the PID file and writes the current PID into it.
func acquireDaemonLock(path string) (*pidLock, error) {
	f, err := openPIDLock(path, true)
	if errors.Is(err, errLocked) {
		pid, _ := readLockedPID(path)
		return nil, fmt.Errorf("%w (pid %d)", ErrDaemonRunning, pid)
	}
	if err != nil {
		return nil, err
	}
	err = f.Truncate(0)
	if err == nil {
		_, err = f.WriteAt([]byte(strconv.Itoa(os.Getpid())), 0)
	}
	if err == nil {
		err = f.Sync()
	}
	if err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("failed to write PID file: %w", err)
	}
	return &pidLock{f: f}, nil
}

// release empties the PID file and unlocks it. The file is not removed:
// removing a lock file lets two processes lock two different inodes.
func (l *pidLock) release() {
	_ = l.f.Truncate(0)
	_ = l.f.Close()
}

// openReadyPipe returns the pipe inherited from the start command, or nil when
// fdStr does not name an inherited pipe (for example when the variable was set
// by hand), so a wrong value never makes us write to or close an unrelated file.
func openReadyPipe(fdStr string) *os.File {
	fd, err := strconv.Atoi(fdStr)
	if err != nil || fd < 3 {
		return nil
	}
	var st syscall.Stat_t
	if err := syscall.Fstat(fd, &st); err != nil {
		return nil
	}
	if uint32(st.Mode)&syscall.S_IFMT != syscall.S_IFIFO {
		return nil
	}
	syscall.CloseOnExec(fd)
	return os.NewFile(uintptr(fd), "gocli-ready")
}

// runDaemonChild runs handler inside the process started by the start command:
// it takes the PID file lock (or exits if another daemon holds it), tells the
// start command it is ready, runs handler and releases the lock when handler
// returns.
func (c *Cli) runDaemonChild(fdStr string, handler CliHandler) {
	c.daemon = true

	ready := openReadyPipe(fdStr)
	report := func(msg string) {
		if ready == nil {
			return
		}
		_, _ = io.WriteString(ready, msg+"\n")
		_ = ready.Close()
		ready = nil
	}
	defer report("error: daemon stopped before it was ready")

	if err := os.MkdirAll(c.runtimePath, 0o750); err != nil {
		c.cmdErr = fmt.Errorf("failed to create runtime directory: %w", err)
		report("error: " + c.cmdErr.Error())
		return
	}

	lock, err := acquireDaemonLock(c.pidFile)
	if err != nil {
		c.cmdErr = err
		var pid int
		if errors.Is(err, ErrDaemonRunning) {
			pid, _ = readLockedPID(c.pidFile)
			report("running " + strconv.Itoa(pid))
		} else {
			report("error: " + err.Error())
		}
		return
	}
	defer lock.release()

	report("ok")
	handler(c)
}

// startDaemon starts `command` as a detached daemon process and waits until it
// holds the PID file lock.
func (c *Cli) startDaemon(command, startCmd string) error {
	if c.daemon || os.Getenv(daemonEnv) != "" {
		return errors.New("refusing to start a daemon from inside the daemon")
	}

	if err := os.MkdirAll(c.runtimePath, 0o750); err != nil {
		return fmt.Errorf("failed to create runtime directory: %w", err)
	}

	// Friendly early check; the daemon itself re-checks under the lock, which
	// is what actually prevents two daemons when two starts race.
	if pid, running, err := c.daemonStatus(); err != nil {
		return err
	} else if running {
		return fmt.Errorf("%w (pid %d)", ErrDaemonRunning, pid)
	}

	exe, err := os.Executable()
	if err != nil {
		return fmt.Errorf("failed to resolve executable: %w", err)
	}

	logFile, err := os.OpenFile(c.logFile, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o640)
	if err != nil {
		return fmt.Errorf("failed to open log file: %w", err)
	}
	defer logFile.Close()

	r, w, err := os.Pipe()
	if err != nil {
		return fmt.Errorf("failed to create pipe: %w", err)
	}
	defer r.Close()

	cmd := exec.Command(exe, daemonArgs(c.Args.GetRawArgs(), command, startCmd)...)
	// Keep argv[0] as invoked (for example a symlink name), so the daemon
	// derives the same PID/log file names as this process.
	cmd.Args[0] = os.Args[0]
	cmd.Env = append(os.Environ(), daemonEnv+"=3") // ExtraFiles[0] is fd 3
	cmd.Stdout = logFile
	cmd.Stderr = logFile
	cmd.ExtraFiles = []*os.File{w}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true} // Detach the process

	err = cmd.Start()
	_ = w.Close()
	if err != nil {
		return fmt.Errorf("failed to start daemon: %w", err)
	}

	msgCh := make(chan string, 1)
	go func() {
		b, _ := io.ReadAll(io.LimitReader(r, 4096))
		msgCh <- strings.TrimSpace(string(b))
	}()

	select {
	case msg := <-msgCh:
		switch {
		case msg == "ok":
			fmt.Printf("Daemon started (pid %d), log: %s\n", cmd.Process.Pid, c.logFile)
			_ = cmd.Process.Release()
			return nil
		case strings.HasPrefix(msg, "running "):
			_ = cmd.Wait()
			return fmt.Errorf("%w (pid %s)", ErrDaemonRunning, strings.TrimPrefix(msg, "running "))
		case msg == "":
			_ = cmd.Wait()
			return fmt.Errorf("daemon exited before it was ready, see %s", c.logFile)
		default:
			_ = cmd.Wait()
			return fmt.Errorf("failed to start daemon: %s", strings.TrimPrefix(msg, "error: "))
		}
	case <-time.After(daemonStartTimeout):
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		return fmt.Errorf("daemon was not ready after %s and was killed, see %s", daemonStartTimeout, c.logFile)
	}
}

// stopDaemon sends SIGTERM to the daemon holding the PID file lock and waits
// for it to exit.
func (c *Cli) stopDaemon() error {
	f, err := openPIDLock(c.pidFile, false)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return ErrDaemonNotRunning
	case err == nil:
		// No live daemon holds the lock: any PID in the file is stale and may
		// now belong to an unrelated process, so never signal it.
		_ = f.Truncate(0)
		_ = f.Close()
		return ErrDaemonNotRunning
	case !errors.Is(err, errLocked):
		return fmt.Errorf("failed to check PID file: %w", err)
	}

	pid, err := readLockedPID(c.pidFile)
	if err != nil {
		return fmt.Errorf("PID file %s is locked but unusable: %w", c.pidFile, err)
	}

	process, err := os.FindProcess(pid)
	if err != nil {
		return fmt.Errorf("failed to find process %d: %w", pid, err)
	}
	if err := process.Signal(syscall.SIGTERM); err != nil {
		return fmt.Errorf("failed to stop process %d: %w", pid, err)
	}
	fmt.Printf("Stopping daemon (pid %d)...\n", pid)

	deadline := time.Now().Add(c.stopTimeout)
	for {
		running, err := pidFileLocked(c.pidFile)
		if err != nil {
			return err
		}
		if !running {
			fmt.Println("Daemon stopped.")
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("daemon (pid %d) is still running %s after SIGTERM", pid, c.stopTimeout)
		}
		time.Sleep(100 * time.Millisecond)
	}
}
