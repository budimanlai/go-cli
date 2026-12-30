//go:build darwin || linux || freebsd || netbsd || openbsd || dragonfly

package gocli

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// --- signals ---------------------------------------------------------------

// A real SIGTERM/SIGINT must let the running OnLoop finish, then run
// OnShutdown once, then make RunLoop return (v1.1.0 called os.Exit from a
// signal goroutine, concurrently with OnLoop).
func TestRunLoopShutdownOnSignal(t *testing.T) {
	for _, sig := range []syscall.Signal{syscall.SIGTERM, syscall.SIGINT} {
		t.Run(sig.String(), func(t *testing.T) {
			c := NewCli()
			out := &syncBuffer{}
			c.logOut = out
			var loops, shutdowns atomic.Int32
			var loopFinished, finishedBeforeShutdown atomic.Bool

			done := runLoopAsync(t, c, CliRunLoop{
				OnLoop: func() {
					if loops.Add(1) > 1 {
						return
					}
					// Signals are registered before the first OnLoop call.
					assert.NoError(t, syscall.Kill(os.Getpid(), sig))
					time.Sleep(100 * time.Millisecond)
					loopFinished.Store(true)
				},
				OnShutdown: func() {
					shutdowns.Add(1)
					finishedBeforeShutdown.Store(loopFinished.Load())
				},
			})
			waitDone(t, done, 3*time.Second)

			assert.Equal(t, int32(1), loops.Load(), "OnLoop ran after the shutdown signal")
			assert.Equal(t, int32(1), shutdowns.Load())
			assert.True(t, finishedBeforeShutdown.Load(), "OnShutdown ran while OnLoop was still running")
			assert.True(t, c.IsShuttingDown())
			assert.Contains(t, out.String(), "Shutdown signal received")
			assert.Contains(t, out.String(), "Shutdown done...")
		})
	}
}

// SIGHUP reloads into the same *goconfig.Config while OnLoop keeps reading it
// (run with -race: v1.1.0 swapped the c.Config pointer under a private mutex
// and leaked a file watcher per SIGHUP).
func TestRunLoopSIGHUPReloadsConfig(t *testing.T) {
	path := writeConfig(t, testConfig)
	c := NewCliWithConfig(CliOptions{ConfigFile: []string{path}})
	c.LoadConfig()
	t.Cleanup(func() { _ = c.Close() })
	out := &syncBuffer{}
	c.logOut = out
	before := c.Config

	var sent atomic.Bool
	var badReads atomic.Int32
	done := runLoopAsync(t, c, CliRunLoop{
		OnLoop: func() {
			if c.Config.GetString("database.hostname") != "127.0.0.1" {
				badReads.Add(1)
			}
			if !sent.Swap(true) {
				assert.NoError(t, syscall.Kill(os.Getpid(), syscall.SIGHUP))
				return
			}
			if strings.Count(out.String(), "Configuration successfully reloaded.") >= 2 {
				c.Shutdown()
			} else if strings.Contains(out.String(), "Configuration successfully reloaded.") {
				assert.NoError(t, syscall.Kill(os.Getpid(), syscall.SIGHUP))
			}
		},
	})
	waitDone(t, done, 5*time.Second)

	assert.Same(t, before, c.Config, "SIGHUP must not replace c.Config")
	assert.Equal(t, "127.0.0.1", c.Config.GetString("database.hostname"))
	assert.Equal(t, int32(0), badReads.Load())
	assert.NotContains(t, out.String(), "Failed to load configuration")
}

// SIGHUP on a Cli whose config was never loaded loads it.
func TestRunLoopSIGHUPLoadsConfigNotYetLoaded(t *testing.T) {
	path := writeConfig(t, testConfig)
	c := NewCliWithConfig(CliOptions{ConfigFile: []string{path}})
	t.Cleanup(func() { _ = c.Close() })
	out := &syncBuffer{}
	c.logOut = out

	var sent atomic.Bool
	done := runLoopAsync(t, c, CliRunLoop{
		OnLoop: func() {
			if !sent.Swap(true) {
				assert.NoError(t, syscall.Kill(os.Getpid(), syscall.SIGHUP))
				return
			}
			if strings.Contains(out.String(), "Configuration successfully reloaded.") {
				c.Shutdown()
			}
		},
	})
	waitDone(t, done, 5*time.Second)

	assert.Equal(t, "127.0.0.1", c.Config.GetString("database.hostname"))
}

// --- PID file and stop -----------------------------------------------------

func TestParsePID(t *testing.T) {
	valid := map[string]int{"1234": 1234, "1234\n": 1234, "  42 \r\n": 42}
	for in, want := range valid {
		pid, err := parsePID([]byte(in))
		require.NoError(t, err, "%q", in)
		assert.Equal(t, want, pid)
	}
	invalid := []string{"", "  ", "-1", "0", "1", "abc", "12abc", "1.5", strconv.Itoa(os.Getpid())}
	for _, in := range invalid {
		_, err := parsePID([]byte(in))
		assert.Error(t, err, "%q must be rejected", in)
	}
}

func TestStopDaemonWithoutPIDFile(t *testing.T) {
	c := NewCliWithConfig(CliOptions{RuntimePath: t.TempDir()})
	assertErrorIs(t, c.stopDaemon(), ErrDaemonNotRunning)
}

// A PID file nobody holds the lock on is stale, whatever it contains: stop
// must never signal it. v1.1.0 sent SIGTERM to the PID (kill(-1) kills every
// process of the user; a reused PID kills an unrelated process).
func TestStopDaemonNeverSignalsStalePID(t *testing.T) {
	victim := exec.Command("sleep", "30")
	require.NoError(t, victim.Start())
	t.Cleanup(func() { _ = victim.Process.Kill(); _ = victim.Wait() })

	for _, content := range []string{"-1", "0", "1", "garbage", strconv.Itoa(victim.Process.Pid)} {
		c := NewCliWithConfig(CliOptions{RuntimePath: t.TempDir()})
		require.NoError(t, os.WriteFile(c.pidFile, []byte(content), 0o640))

		assertErrorIs(t, c.stopDaemon(), ErrDaemonNotRunning, content)

		data, err := os.ReadFile(c.pidFile)
		require.NoError(t, err)
		assert.Empty(t, data, "stale PID %q must be cleared", content)
	}
	assert.NoError(t, victim.Process.Signal(syscall.Signal(0)), "unrelated process was killed")
}

// Even when the lock is held, a PID file with an unusable PID is refused.
func TestStopDaemonLockedWithInvalidPID(t *testing.T) {
	for _, content := range []string{"-1", "0", "1", "garbage", strconv.Itoa(os.Getpid())} {
		c := NewCliWithConfig(CliOptions{RuntimePath: t.TempDir()})
		f, err := openPIDLock(c.pidFile, true)
		require.NoError(t, err)
		_, err = f.WriteString(content)
		require.NoError(t, err)

		err = c.stopDaemon()
		require.Error(t, err, content)
		assert.False(t, errors.Is(err, ErrDaemonNotRunning), content)
		assert.Contains(t, err.Error(), "unusable", content)
		_ = f.Close()
	}
}

func TestDaemonStatusAndAcquireWhileLocked(t *testing.T) {
	c := NewCliWithConfig(CliOptions{RuntimePath: t.TempDir()})

	_, running, err := c.daemonStatus()
	require.NoError(t, err)
	assert.False(t, running)

	f, err := openPIDLock(c.pidFile, true)
	require.NoError(t, err)
	defer f.Close()
	_, err = f.WriteString("4242")
	require.NoError(t, err)

	pid, running, err := c.daemonStatus()
	require.NoError(t, err)
	assert.True(t, running)
	assert.Equal(t, 4242, pid)

	_, err = acquireDaemonLock(c.pidFile)
	assertErrorIs(t, err, ErrDaemonRunning)

	// start refuses without spawning anything.
	c.Args.Command = "mulai"
	assertErrorIs(t, c.startDaemon("run", "mulai"), ErrDaemonRunning)
}

// The daemon process takes the lock and writes its PID, refuses to run when
// another daemon holds the lock, and empties the PID file when it ends.
func TestRunDaemonChildLockLifecycle(t *testing.T) {
	c := NewCliWithConfig(CliOptions{RuntimePath: filepath.Join(t.TempDir(), "rt")})

	var ran bool
	c.runDaemonChild("", func(c *Cli) {
		ran = true
		data, err := os.ReadFile(c.pidFile)
		require.NoError(t, err)
		assert.Equal(t, strconv.Itoa(os.Getpid()), string(data))
		locked, err := pidFileLocked(c.pidFile)
		require.NoError(t, err)
		assert.True(t, locked)
	})
	require.True(t, ran)
	assert.NoError(t, c.cmdErr)
	assert.True(t, c.daemon)

	data, err := os.ReadFile(c.pidFile)
	require.NoError(t, err)
	assert.Empty(t, data)
	locked, err := pidFileLocked(c.pidFile)
	require.NoError(t, err)
	assert.False(t, locked)

	// Another daemon holds the lock: the handler must not run.
	f, err := openPIDLock(c.pidFile, true)
	require.NoError(t, err)
	defer f.Close()
	_, err = f.WriteString("4242")
	require.NoError(t, err)
	c2 := NewCliWithConfig(CliOptions{RuntimePath: c.runtimePath})
	c2.runDaemonChild("", func(*Cli) { t.Fatal("handler ran while another daemon holds the lock") })
	assertErrorIs(t, c2.cmdErr, ErrDaemonRunning)
}

func TestStartDaemonRefusesInsideDaemon(t *testing.T) {
	c := NewCliWithConfig(CliOptions{RuntimePath: t.TempDir()})
	c.daemon = true
	assert.Error(t, c.startDaemon("run", "mulai"))

	c.daemon = false
	t.Setenv(daemonEnv, "3")
	assert.Error(t, c.startDaemon("run", "mulai"))
}

func TestOpenReadyPipeOnlyAcceptsPipes(t *testing.T) {
	for _, fd := range []string{"", "x", "-1", "0", "1", "2", "9999"} {
		assert.Nil(t, openReadyPipe(fd), fd)
	}

	f, err := os.CreateTemp(t.TempDir(), "regular")
	require.NoError(t, err)
	defer f.Close()
	assert.Nil(t, openReadyPipe(strconv.Itoa(int(f.Fd()))), "regular file")

	r, w, err := os.Pipe()
	require.NoError(t, err)
	defer r.Close()
	// openReadyPipe wraps the fd in a new *os.File; dup it so closing that
	// file does not close w underneath its own finalizer.
	dup, err := syscall.Dup(int(w.Fd()))
	require.NoError(t, err)
	_ = w.Close()
	p := openReadyPipe(strconv.Itoa(dup))
	require.NotNil(t, p)
	_ = p.Close()
}

// --- end to end: start / stop a real daemon --------------------------------

func TestDaemonStartStopEndToEnd(t *testing.T) {
	rt := filepath.Join(t.TempDir(), "rt") // created by start
	t.Setenv(testAppEnv, "1")
	t.Setenv(testAppRuntimeEnv, rt)

	// Flag before the start command: v1.1.0 dropped "port=8080" and re-ran
	// "mulai" in the child forever (fork bomb).
	c := newCliWithArgs(t, CliOptions{RuntimePath: rt, StopTimeout: 10 * time.Second}, "port=8080", "mulai")
	require.Equal(t, "mulai", c.Args.Command)

	require.NoError(t, c.startDaemon("run", "mulai"))

	data, err := os.ReadFile(c.pidFile)
	require.NoError(t, err)
	pid, err := parsePID(data)
	require.NoError(t, err)
	t.Cleanup(func() {
		if locked, _ := pidFileLocked(c.pidFile); locked {
			_ = syscall.Kill(pid, syscall.SIGKILL)
		}
		var ws syscall.WaitStatus
		_, _ = syscall.Wait4(pid, &ws, syscall.WNOHANG, nil)
	})

	marker := func(name string) string {
		b, _ := os.ReadFile(filepath.Join(rt, name))
		return string(b)
	}
	waitFor(t, 5*time.Second, "first OnLoop in the daemon", func() bool { return marker("loop") != "" })
	assert.Equal(t, "run 8080", marker("args"), "daemon must run the service command with the flags")

	// Exactly one daemon: a second start is refused.
	assertErrorIs(t, c.startDaemon("run", "mulai"), ErrDaemonRunning)
	gotPID, running, err := c.daemonStatus()
	require.NoError(t, err)
	assert.True(t, running)
	assert.Equal(t, pid, gotPID)

	// stop waits for OnShutdown (200ms) and for the process to exit.
	require.NoError(t, c.stopDaemon())
	assert.Equal(t, "1", marker("shutdown"), "OnShutdown did not finish before stop returned")
	assert.Equal(t, "1", marker("returned"), "RunLoop did not return")

	data, err = os.ReadFile(c.pidFile)
	require.NoError(t, err)
	assert.Empty(t, data, "daemon must clear the PID file on exit")

	exited := make(chan syscall.WaitStatus, 1)
	go func() {
		var ws syscall.WaitStatus
		_, _ = syscall.Wait4(pid, &ws, 0, nil)
		exited <- ws
	}()
	select {
	case ws := <-exited:
		assert.True(t, ws.Exited(), "daemon must exit normally, got %v", ws)
		assert.Equal(t, 0, ws.ExitStatus())
	case <-time.After(5 * time.Second):
		t.Fatal("daemon process did not exit")
	}

	assertErrorIs(t, c.stopDaemon(), ErrDaemonNotRunning)
	assert.Contains(t, marker(filepath.Base(c.logFile)), "Shutdown done...")
}

// When the daemon cannot start (the PID file directory is not writable), start
// reports the error instead of leaving an orphan process behind.
func TestDaemonStartReportsChildFailure(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	rt := t.TempDir()
	t.Setenv(testAppEnv, "1")
	t.Setenv(testAppRuntimeEnv, rt)
	c := newCliWithArgs(t, CliOptions{RuntimePath: rt}, "mulai")

	// The parent can open the log file, but the child cannot create the PID file.
	logF, err := os.OpenFile(c.logFile, os.O_CREATE|os.O_WRONLY, 0o640)
	require.NoError(t, err)
	_ = logF.Close()
	require.NoError(t, os.Chmod(rt, 0o500))
	t.Cleanup(func() { _ = os.Chmod(rt, 0o700) })

	err = c.startDaemon("run", "mulai")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to start daemon")
	_, statErr := os.Stat(c.pidFile)
	assert.True(t, os.IsNotExist(statErr))
}
