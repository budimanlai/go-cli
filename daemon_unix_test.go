//go:build darwin || linux || freebsd || netbsd || openbsd || dragonfly

package gocli

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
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

// readConfigFor reads c.Config in a tight loop for d, to give the race
// detector every chance to see a concurrent unlocked write.
func readConfigFor(c *Cli, d time.Duration, bad *atomic.Int32) {
	for end := time.Now().Add(d); time.Now().Before(end); {
		if c.Config.GetString("database.hostname") != "127.0.0.1" {
			bad.Add(1)
		}
	}
}

// Config files set but never loaded: RunLoop loads them before the first
// OnLoop, and a SIGHUP while OnLoop keeps reading c.Config is only a locked
// Reload (run with -race). Before, the first SIGHUP called go-config's Open,
// which fills the map without its lock: "concurrent map read and map write".
func TestRunLoopSIGHUPWithConfigNotLoadedByCaller(t *testing.T) {
	path := writeConfig(t, testConfig)
	c := NewCliWithConfig(CliOptions{ConfigFile: []string{path}})
	t.Cleanup(func() { _ = c.Close() })
	out := &syncBuffer{}
	c.logOut = out

	var sent atomic.Bool
	var bad atomic.Int32
	done := runLoopAsync(t, c, CliRunLoop{
		OnLoop: func() {
			if !sent.Swap(true) {
				assert.NoError(t, syscall.Kill(os.Getpid(), syscall.SIGHUP))
			}
			readConfigFor(c, 20*time.Millisecond, &bad)
			if strings.Contains(out.String(), "Configuration successfully reloaded.") {
				c.Shutdown()
			}
		},
	})
	waitDone(t, done, 5*time.Second)

	assert.Equal(t, int32(0), bad.Load(), "OnLoop saw the config unloaded or half loaded")
	assert.Equal(t, "127.0.0.1", c.Config.GetString("database.hostname"))
	assert.NotContains(t, out.String(), "Failed to load configuration")
}

// When the initial load failed, a later SIGHUP does the first load while
// OnLoop keeps reading c.Config (run with -race). With go-config v0.0.5 this
// was "concurrent map read and map write"; v0.0.6 swaps the values in under
// its lock.
func TestRunLoopSIGHUPFirstLoadDuringLoop(t *testing.T) {
	path := filepath.Join(t.TempDir(), "main.conf") // created after RunLoop started
	c := NewCliWithConfig(CliOptions{ConfigFile: []string{path}})
	t.Cleanup(func() { _ = c.Close() })
	out := &syncBuffer{}
	c.logOut = out

	var sent atomic.Bool
	var seen atomic.Bool
	done := runLoopAsync(t, c, CliRunLoop{
		OnLoop: func() {
			if !sent.Swap(true) {
				assert.NoError(t, os.WriteFile(path, []byte(testConfig), 0o600))
				assert.NoError(t, syscall.Kill(os.Getpid(), syscall.SIGHUP))
			}
			for end := time.Now().Add(20 * time.Millisecond); time.Now().Before(end); {
				switch c.Config.GetString("database.hostname") {
				case "127.0.0.1":
					seen.Store(true)
				case "":
				default:
					t.Error("unexpected value")
				}
			}
			if seen.Load() && strings.Contains(out.String(), "Configuration successfully reloaded.") {
				c.Shutdown()
			}
		},
	})
	waitDone(t, done, 5*time.Second)

	assert.Contains(t, out.String(), "Failed to load configuration", "the initial load failure is logged")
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

// An unlocked PID file with unusable content is ignored: nothing is signalled
// and the file is left alone. v1.1.0 sent SIGTERM to it (kill(-1) kills every
// process of the user).
func TestStopDaemonUnlockedInvalidPID(t *testing.T) {
	for _, content := range []string{"", "-1", "0", "1", "garbage", strconv.Itoa(os.Getpid())} {
		c := NewCliWithConfig(CliOptions{RuntimePath: t.TempDir()})
		require.NoError(t, os.WriteFile(c.pidFile, []byte(content), 0o640))

		assertErrorIs(t, c.stopDaemon(), ErrDaemonNotRunning, content)

		data, err := os.ReadFile(c.pidFile)
		require.NoError(t, err)
		assert.Equal(t, content, string(data), "stop must not modify the PID file")
	}
}

// deadPID returns the PID of a process that has exited and been reaped.
func deadPID(t *testing.T) int {
	t.Helper()
	p := exec.Command("true")
	require.NoError(t, p.Run())
	return p.Process.Pid
}

// A PID that is proven dead is stale: stop clears it, start proceeds.
func TestStopDaemonUnlockedDeadPIDIsCleared(t *testing.T) {
	c := NewCliWithConfig(CliOptions{RuntimePath: t.TempDir()})
	require.NoError(t, os.WriteFile(c.pidFile, []byte(strconv.Itoa(deadPID(t))), 0o640))

	assertErrorIs(t, c.stopDaemon(), ErrDaemonNotRunning)
	data, err := os.ReadFile(c.pidFile)
	require.NoError(t, err)
	assert.Empty(t, data)

	require.NoError(t, os.WriteFile(c.pidFile, []byte(strconv.Itoa(deadPID(t))), 0o640))
	lock, err := c.acquireDaemonLock()
	require.NoError(t, err)
	lock.release()
}

// A live process in an unlocked PID file that is not this binary may still be
// a v1.1.0 daemon or may be an unrelated process that reused the PID: stop and
// start refuse with a clear error and touch neither the process nor the file.
func TestUnlockedLiveUnrelatedPIDIsNeverTouched(t *testing.T) {
	victim := exec.Command("sleep", "30")
	victim.SysProcAttr = &syscall.SysProcAttr{Setsid: true} // looks like a daemon
	require.NoError(t, victim.Start())
	t.Cleanup(func() { _ = victim.Process.Kill(); _ = victim.Wait() })
	content := strconv.Itoa(victim.Process.Pid)

	c := NewCliWithConfig(CliOptions{RuntimePath: t.TempDir()})
	require.NoError(t, os.WriteFile(c.pidFile, []byte(content), 0o640))

	err := c.stopDaemon()
	assertErrorIs(t, err, ErrLegacyDaemon)
	var legacy *LegacyDaemonError
	require.True(t, errors.As(err, &legacy))
	assert.Equal(t, victim.Process.Pid, legacy.PID)
	assert.Contains(t, err.Error(), "legacy daemon pid "+content)
	assert.Contains(t, err.Error(), "stop it with the old binary or kill it manually")

	assertErrorIs(t, c.startDaemon("run", "mulai"), ErrLegacyDaemon)
	_, err = c.acquireDaemonLock()
	assertErrorIs(t, err, ErrLegacyDaemon)

	data, err := os.ReadFile(c.pidFile)
	require.NoError(t, err)
	assert.Equal(t, content, string(data), "PID file must be left alone")
	assert.NoError(t, victim.Process.Signal(syscall.Signal(0)), "unrelated process was signalled")
}

// On Linux a live process that started after the PID file was written got the
// PID by reuse, so the original daemon is dead: the file is stale and the
// process is not signalled. Other platforms cannot tell and refuse.
func TestUnlockedReusedPID(t *testing.T) {
	victim := exec.Command("sleep", "30")
	victim.SysProcAttr = &syscall.SysProcAttr{Setsid: true} // looks like a daemon
	require.NoError(t, victim.Start())
	t.Cleanup(func() { _ = victim.Process.Kill(); _ = victim.Wait() })

	c := NewCliWithConfig(CliOptions{RuntimePath: t.TempDir()})
	require.NoError(t, os.WriteFile(c.pidFile, []byte(strconv.Itoa(victim.Process.Pid)), 0o640))
	old := time.Now().Add(-time.Hour)
	require.NoError(t, os.Chtimes(c.pidFile, old, old))

	err := c.stopDaemon()
	data, _ := os.ReadFile(c.pidFile)
	if runtime.GOOS == "linux" {
		assertErrorIs(t, err, ErrDaemonNotRunning)
		assert.Empty(t, data)
	} else {
		assertErrorIs(t, err, ErrLegacyDaemon)
		assert.NotEmpty(t, data)
	}
	assert.NoError(t, victim.Process.Signal(syscall.Signal(0)), "process was signalled")
}

// startLegacyDaemon runs the test app's service in its own session, without
// the PID file lock, and writes its PID afterwards: what a v1.1.0 start did.
// With setsid false it is a foreground `run` (as under supervisor) instead.
func startLegacyDaemon(t *testing.T, c *Cli, rt string, setsid bool) (*exec.Cmd, <-chan struct{}) {
	t.Helper()
	exe, err := os.Executable()
	require.NoError(t, err)
	cmd := exec.Command(exe, "run")
	cmd.Args[0] = os.Args[0]
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: setsid}
	cmd.Env = append(os.Environ(), testAppEnv+"=1", testAppRuntimeEnv+"="+rt)
	require.NoError(t, cmd.Start())
	exited := make(chan struct{})
	go func() { _ = cmd.Wait(); close(exited) }() // reap it like init would
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		<-exited
	})
	require.NoError(t, os.WriteFile(c.pidFile, []byte(strconv.Itoa(cmd.Process.Pid)), 0o644))
	waitFor(t, 5*time.Second, "legacy daemon loop", func() bool {
		_, err := os.Stat(filepath.Join(rt, "loop"))
		return err == nil
	})
	return cmd, exited
}

// Upgrade path: a daemon started by v1.1.0 does not hold the lock. start must
// refuse (no second daemon), and stop must stop it when it is verified as this
// binary (Linux), otherwise refuse with a clear error and leave it running.
func TestLegacyDaemonUpgrade(t *testing.T) {
	rt := t.TempDir()
	c := NewCliWithConfig(CliOptions{RuntimePath: rt, StopTimeout: 10 * time.Second})
	cmd, exited := startLegacyDaemon(t, c, rt, true)
	pid := cmd.Process.Pid

	_, running, err := c.daemonStatus()
	require.NoError(t, err)
	assert.False(t, running, "a legacy daemon holds no lock")

	assertErrorIs(t, c.startDaemon("run", "mulai"), ErrLegacyDaemon, "start must refuse")
	_, err = c.acquireDaemonLock()
	assertErrorIs(t, err, ErrLegacyDaemon, "the daemon child must refuse too")

	err = c.stopDaemon()
	data, _ := os.ReadFile(c.pidFile)
	if runtime.GOOS != "linux" {
		assertErrorIs(t, err, ErrLegacyDaemon)
		assert.Contains(t, err.Error(), "legacy daemon pid "+strconv.Itoa(pid))
		assert.Equal(t, strconv.Itoa(pid), string(data), "PID file must be left alone")
		select {
		case <-exited:
			t.Fatal("unverified legacy daemon was stopped")
		default:
		}
		return
	}

	require.NoError(t, err)
	<-exited
	b, _ := os.ReadFile(filepath.Join(rt, "shutdown"))
	assert.Equal(t, "1", string(b), "legacy daemon must shut down gracefully")
	assert.Empty(t, data, "PID file is cleared once the legacy daemon is gone")
	assertErrorIs(t, c.stopDaemon(), ErrDaemonNotRunning)
}

func TestClassifyLiveProcess(t *testing.T) {
	written := time.Now()
	start := written.Add(-time.Second)
	// leader builds the info of a session leader (what every daemon is).
	leader := func(argv0, exe string, start time.Time) procInfo {
		return procInfo{pid: 100, sid: 100, argv0: argv0, exe: exe, start: start}
	}
	cases := []struct {
		name  string
		info  procInfo
		state pidState
	}{
		{"start unknown", procInfo{pid: 100, sid: 100, argv0: "/srv/app", exe: "/srv/app"}, pidUnverified},
		{"session unknown", procInfo{pid: 100, argv0: "/srv/app", exe: "/srv/app", start: start}, pidUnverified},
		{"started long after the file", leader("/srv/app", "/srv/app", written.Add(time.Hour)), pidDead},
		{"same executable", leader("x", "/srv/app", start), pidLegacy},
		{"binary replaced in place", leader("./app", "/srv/app", start), pidLegacy},
		{"argv0 has the binary name", leader("./app", "/srv/dist/app-1.1.0", start), pidLegacy},
		{"within the clock slack", leader("./app", "", written.Add(time.Minute)), pidLegacy},
		{"other program", leader("/bin/sleep", "/bin/sleep", start), pidUnverified},
		{"nothing known", leader("", "", start), pidUnverified},
		// Same binary run in the foreground (supervisor does not setsid):
		// not a daemon, so the PID was reused and must not be signalled.
		{"foreground run of the same binary", procInfo{pid: 100, sid: 42, argv0: "./app", exe: "/srv/app", start: start}, pidDead},
	}
	for _, tc := range cases {
		state, _ := classifyLiveProcess(tc.info, written, "app", "/srv/app")
		assert.Equal(t, tc.state, state, tc.name)
	}
}

// A foreground `run` of the same binary (supervisor starts it without setsid)
// whose PID happens to be the one in a stale, unlocked PID file must never be
// signalled. On Linux it is recognised as a PID reuse (not a session leader),
// so the file is stale; other platforms cannot tell and refuse.
func TestForegroundRunWithStalePIDIsNotSignalled(t *testing.T) {
	rt := t.TempDir()
	c := NewCliWithConfig(CliOptions{RuntimePath: rt, StopTimeout: 5 * time.Second})
	cmd, exited := startLegacyDaemon(t, c, rt, false)
	pid := strconv.Itoa(cmd.Process.Pid)

	err := c.stopDaemon()
	data, _ := os.ReadFile(c.pidFile)
	if runtime.GOOS == "linux" {
		assertErrorIs(t, err, ErrDaemonNotRunning)
		assert.Empty(t, data, "stale PID file is cleared")

		require.NoError(t, os.WriteFile(c.pidFile, []byte(pid), 0o644))
		lock, err := c.acquireDaemonLock()
		require.NoError(t, err, "a foreground run must not block start")
		lock.release()
	} else {
		assertErrorIs(t, err, ErrLegacyDaemon)
		assert.Equal(t, pid, string(data))
	}

	select {
	case <-exited:
		t.Fatal("the foreground process was stopped")
	case <-time.After(300 * time.Millisecond):
	}
	_, statErr := os.Stat(filepath.Join(rt, "shutdown"))
	assert.True(t, os.IsNotExist(statErr), "the foreground process received SIGTERM")
}

// Probes by start/stop hold the lock for an instant; they must not make a
// concurrent start or status check believe a daemon is running.
func TestBriefLockHolderIsNotADaemon(t *testing.T) {
	c := NewCliWithConfig(CliOptions{RuntimePath: t.TempDir()})
	holdBriefly := func() <-chan struct{} {
		f, err := openPIDLock(c.pidFile, true)
		require.NoError(t, err)
		done := make(chan struct{})
		go func() {
			time.Sleep(50 * time.Millisecond)
			_ = f.Close()
			close(done)
		}()
		return done
	}

	done := holdBriefly()
	locked, err := pidFileLocked(c.pidFile)
	require.NoError(t, err)
	assert.False(t, locked)
	<-done

	done = holdBriefly()
	lock, err := c.acquireDaemonLock()
	require.NoError(t, err, "a probe made the daemon fail to start")
	lock.release()
	<-done

	// A real holder is still detected.
	f, err := openPIDLock(c.pidFile, true)
	require.NoError(t, err)
	defer f.Close()
	locked, err = pidFileLocked(c.pidFile)
	require.NoError(t, err)
	assert.True(t, locked)
	_, err = c.acquireDaemonLock()
	assertErrorIs(t, err, ErrDaemonRunning)
	assert.Contains(t, err.Error(), "pid unknown", "no more \"pid 0\"")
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

	_, err = c.acquireDaemonLock()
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

// Two starts racing: the early check must report a daemon that takes the lock
// meanwhile as running, never as a lock-less legacy daemon. The fake daemon
// below locks the file, writes a live PID, then empties and unlocks it, the
// way a real daemon starts and stops. Before, the check probed the lock and
// read the PID in two steps, and saw the live PID as unlocked in between.
func TestPreStartCheckDuringConcurrentDaemonStart(t *testing.T) {
	live := exec.Command("sleep", "30")
	live.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	require.NoError(t, live.Start())
	t.Cleanup(func() { _ = live.Process.Kill(); _ = live.Wait() })

	oldWait, oldReads := lockProbeWait, lockedPIDReads
	lockProbeWait = 0  // probe once, so the fake daemon's lock is seen as a daemon
	lockedPIDReads = 1 // do not wait for the PID of a lock that is gone
	t.Cleanup(func() { lockProbeWait, lockedPIDReads = oldWait, oldReads })

	c := NewCliWithConfig(CliOptions{RuntimePath: t.TempDir()})
	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
			}
			f, err := openPIDLock(c.pidFile, true)
			if err != nil {
				continue // the check holds it right now
			}
			_, _ = f.WriteAt([]byte(strconv.Itoa(live.Process.Pid)), 0)
			time.Sleep(200 * time.Microsecond)
			_ = f.Truncate(0)
			_ = f.Close()
		}
	}()

	var running, free int
	for i := 0; i < 1500; i++ {
		err := c.preStartCheck()
		switch {
		case err == nil:
			free++
		case errors.Is(err, ErrDaemonRunning):
			running++
		default:
			close(stop)
			wg.Wait()
			t.Fatalf("iteration %d: %v", i, err)
		}
	}
	close(stop)
	wg.Wait()
	t.Logf("running=%d free=%d", running, free)
}
