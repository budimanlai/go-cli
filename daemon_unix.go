//go:build darwin || linux || freebsd || netbsd || openbsd || dragonfly

package gocli

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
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

// Lock attempts retry for a while before concluding that a daemon holds the
// lock: the probes made by start/stop hold it only for an instant, a daemon
// holds it for its whole life. Without the retry a probe could make a
// concurrent start fail with "already running".
var (
	lockProbeWait   = 200 * time.Millisecond
	lockAcquireWait = 500 * time.Millisecond
)

// openPIDLockWait is openPIDLock, retrying while the lock is held for up to wait.
func openPIDLockWait(path string, create bool, wait time.Duration) (*os.File, error) {
	deadline := time.Now().Add(wait)
	for {
		f, err := openPIDLock(path, create)
		if !errors.Is(err, errLocked) || time.Now().After(deadline) {
			return f, err
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// lockedPIDReads is how many times readLockedPID reads an empty file (50ms
// apart) before giving up.
var lockedPIDReads = 20

// readLockedPID reads the PID written by the daemon that holds the lock. The
// daemon writes it right after taking the lock, so an empty file is retried
// briefly.
func readLockedPID(path string) (int, error) {
	var lastErr error
	for i := 0; i < lockedPIDReads; i++ {
		data, err := os.ReadFile(path)
		if err != nil {
			return 0, err
		}
		pid, err := parsePID(data)
		if err == nil {
			return pid, nil
		}
		lastErr = err
		if strings.TrimSpace(string(data)) != "" || i == lockedPIDReads-1 {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	return 0, lastErr
}

// pidFileLocked reports whether a daemon currently holds the PID file lock.
func pidFileLocked(path string) (bool, error) {
	f, err := openPIDLockWait(path, false, lockProbeWait)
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

// binaryName is the name the PID file is derived from.
func (c *Cli) binaryName() string {
	return strings.TrimSuffix(filepath.Base(c.pidFile), ".pid")
}

// inspectUnlockedPID classifies the PID stored in a PID file that no daemon
// holds the lock on. Such a file is either stale or was written by go-cli
// v1.1.0, whose daemons never lock it.
func (c *Cli) inspectUnlockedPID() (int, pidState, string) {
	data, err := os.ReadFile(c.pidFile)
	if err != nil {
		return 0, pidNone, ""
	}
	pid, err := parsePID(data)
	if err != nil {
		return 0, pidNone, ""
	}
	st, err := os.Stat(c.pidFile)
	if err != nil {
		return pid, pidUnverified, err.Error()
	}
	if !processAlive(pid) {
		return pid, pidDead, ""
	}
	info, err := readProcInfo(pid)
	if err != nil {
		return pid, pidUnverified, err.Error()
	}
	self, err := os.Executable()
	if err == nil {
		if resolved, err := filepath.EvalSymlinks(self); err == nil {
			self = resolved
		}
	}
	state, reason := classifyLiveProcess(info, st.ModTime(), c.binaryName(), self)
	if state == pidLegacy || state == pidUnverified {
		// The process may have exited while it was inspected.
		if !processAlive(pid) {
			return pid, pidDead, ""
		}
	}
	return pid, state, reason
}

// pidLock is the PID file lock held by the daemon for its whole life.
type pidLock struct{ f *os.File }

// acquireDaemonLock locks the PID file and writes the current PID into it. It
// refuses when another daemon holds the lock, or when the file names a live
// process that may be a lock-less (v1.1.0) daemon.
func (c *Cli) acquireDaemonLock() (*pidLock, error) {
	f, err := openPIDLockWait(c.pidFile, true, lockAcquireWait)
	if errors.Is(err, errLocked) {
		pid, _ := readLockedPID(c.pidFile)
		return nil, fmt.Errorf("%w (%s)", ErrDaemonRunning, pidText(pid))
	}
	if err != nil {
		return nil, err
	}
	if pid, state, reason := c.inspectUnlockedPID(); state == pidLegacy || state == pidUnverified {
		_ = f.Close()
		return nil, &LegacyDaemonError{PID: pid, Reason: reason}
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

	lock, err := c.acquireDaemonLock()
	if err != nil {
		c.cmdErr = err
		var legacy *LegacyDaemonError
		switch {
		case errors.As(err, &legacy):
			report("legacy " + strconv.Itoa(legacy.PID) + " " + legacy.Reason)
		case errors.Is(err, ErrDaemonRunning):
			pid, _ := readLockedPID(c.pidFile)
			report("running " + strconv.Itoa(pid))
		default:
			report("error: " + err.Error())
		}
		return
	}
	defer lock.release()

	report("ok")
	handler(c)
}

// preStartCheck refuses to start when a daemon holds the PID file lock or the
// file names a live lock-less (v1.1.0) daemon. The unlocked file is inspected
// while holding the lock, so a daemon that starts concurrently cannot write
// its PID in between and be mistaken for a lock-less one.
func (c *Cli) preStartCheck() error {
	f, err := openPIDLockWait(c.pidFile, false, lockProbeWait)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil
	case errors.Is(err, errLocked):
		pid, _ := readLockedPID(c.pidFile)
		return fmt.Errorf("%w (%s)", ErrDaemonRunning, pidText(pid))
	case err != nil:
		return err
	}
	defer f.Close()

	switch pid, state, reason := c.inspectUnlockedPID(); state {
	case pidLegacy:
		return &LegacyDaemonError{PID: pid, Reason: "verified as this binary: run the stop command first"}
	case pidUnverified:
		return &LegacyDaemonError{PID: pid, Reason: reason}
	}
	return nil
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
	if err := c.preStartCheck(); err != nil {
		return err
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
			pid, _ := strconv.Atoi(strings.TrimPrefix(msg, "running "))
			return fmt.Errorf("%w (%s)", ErrDaemonRunning, pidText(pid))
		case strings.HasPrefix(msg, "legacy "):
			_ = cmd.Wait()
			fields := strings.SplitN(strings.TrimPrefix(msg, "legacy "), " ", 2)
			legacy := &LegacyDaemonError{}
			legacy.PID, _ = strconv.Atoi(fields[0])
			if len(fields) == 2 {
				legacy.Reason = fields[1]
			}
			return legacy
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
// for it to exit. When nobody holds the lock it stops a lock-less (v1.1.0)
// daemon only if the process is verified as this binary's daemon.
func (c *Cli) stopDaemon() error {
	f, err := openPIDLockWait(c.pidFile, false, lockProbeWait)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return ErrDaemonNotRunning
	case err == nil:
		// We hold the lock now, so no start can race with us.
		defer f.Close()
		return c.stopUnlocked(f)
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

// stopUnlocked handles a PID file nobody held the lock on; f is that file,
// locked by the caller. The file is only emptied once its PID is known dead.
func (c *Cli) stopUnlocked(f *os.File) error {
	pid, state, reason := c.inspectUnlockedPID()
	switch state {
	case pidNone:
		return ErrDaemonNotRunning
	case pidDead:
		_ = f.Truncate(0)
		return ErrDaemonNotRunning
	case pidUnverified:
		return &LegacyDaemonError{PID: pid, Reason: reason}
	}

	// A daemon started by go-cli v1.1.0, verified as this binary.
	if err := syscall.Kill(pid, syscall.SIGTERM); err != nil {
		return fmt.Errorf("failed to stop process %d: %w", pid, err)
	}
	fmt.Printf("Stopping legacy daemon (pid %d, PID file not locked)...\n", pid)

	deadline := time.Now().Add(c.stopTimeout)
	for processAlive(pid) {
		if time.Now().After(deadline) {
			return fmt.Errorf("legacy daemon (pid %d) is still running %s after SIGTERM", pid, c.stopTimeout)
		}
		time.Sleep(100 * time.Millisecond)
	}
	_ = f.Truncate(0)
	fmt.Println("Daemon stopped.")
	return nil
}
