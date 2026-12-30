package gocli

import (
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// runLoopAsync runs RunLoop in a goroutine and fails the test if it does not
// return within timeout.
func runLoopAsync(t *testing.T, c *Cli, h CliRunLoop) <-chan struct{} {
	t.Helper()
	done := make(chan struct{})
	go func() {
		defer close(done)
		c.RunLoop(h)
	}()
	return done
}

func waitDone(t *testing.T, done <-chan struct{}, timeout time.Duration) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(timeout):
		t.Fatal("RunLoop did not return")
	}
}

func TestNormalizeTimeLoop(t *testing.T) {
	cases := []struct {
		in, want time.Duration
	}{
		{0, 2 * time.Second},
		{-time.Second, 2 * time.Second},
		{1, 2 * time.Second}, // 1ns: busy loop before the fix
		{5, 2 * time.Second}, // TimeLoop: 5 meant as 5s but is 5ns
		{500 * time.Millisecond, 2 * time.Second},
		{1999 * time.Millisecond, 2 * time.Second},
		{2 * time.Second, 2 * time.Second}, // go-api-common debt_worker
		{3 * time.Second, 3 * time.Second}, // go-api-common waviro_worker
		{time.Minute, time.Minute},
	}
	for _, tc := range cases {
		assert.Equal(t, tc.want, normalizeTimeLoop(tc.in, MinTimeLoop), "TimeLoop %s", tc.in)
	}
	assert.Equal(t, 2*time.Second, MinTimeLoop)
}

// A tiny TimeLoop must not turn into a busy loop: the interval is raised to
// the minimum (lowered to 10ms by TestMain).
func TestRunLoopEnforcesMinimumInterval(t *testing.T) {
	c := NewCli()
	c.logOut = &syncBuffer{}
	var loops atomic.Int32

	done := runLoopAsync(t, c, CliRunLoop{
		TimeLoop: time.Nanosecond,
		OnLoop:   func() { loops.Add(1) },
	})
	time.Sleep(105 * time.Millisecond)
	c.Shutdown()
	waitDone(t, done, 2*time.Second)

	assert.LessOrEqual(t, int(loops.Load()), 12, "OnLoop ran more often than every %s", minTimeLoop)
	assert.GreaterOrEqual(t, int(loops.Load()), 1)
}

// OnShutdown must run only after the OnLoop call in progress has finished, and
// OnLoop must not run again after the shutdown request.
func TestRunLoopShutdownWaitsForOnLoop(t *testing.T) {
	c := NewCli()
	c.logOut = &syncBuffer{}
	var loops, shutdowns atomic.Int32
	var loopFinished, finishedBeforeShutdown atomic.Bool

	done := runLoopAsync(t, c, CliRunLoop{
		TimeLoop: time.Millisecond,
		OnLoop: func() {
			loops.Add(1)
			c.Shutdown()
			time.Sleep(50 * time.Millisecond) // still working when shutdown is requested
			loopFinished.Store(true)
		},
		OnShutdown: func() {
			shutdowns.Add(1)
			finishedBeforeShutdown.Store(loopFinished.Load())
		},
	})
	waitDone(t, done, 2*time.Second)

	assert.Equal(t, int32(1), loops.Load())
	assert.Equal(t, int32(1), shutdowns.Load())
	assert.True(t, finishedBeforeShutdown.Load(), "OnShutdown ran while OnLoop was still running")
	assert.True(t, c.IsShuttingDown())
	assert.True(t, c.IsShutdown)
}

func TestRunLoopShutdownFromAnotherGoroutine(t *testing.T) {
	c := NewCli()
	c.logOut = &syncBuffer{}
	var loops, shutdowns atomic.Int32

	done := runLoopAsync(t, c, CliRunLoop{
		OnLoop:     func() { loops.Add(1) },
		OnShutdown: func() { shutdowns.Add(1) },
	})
	waitFor(t, 2*time.Second, "3 loops", func() bool { return loops.Load() >= 3 })
	assert.False(t, c.IsShuttingDown())
	c.Shutdown()
	c.Shutdown() // idempotent
	waitDone(t, done, 2*time.Second)

	assert.Equal(t, int32(1), shutdowns.Load())
	assert.True(t, c.IsShuttingDown())
}

// Code written for v1.1.0 stops the loop by setting c.IsShutdown from OnLoop.
func TestRunLoopLegacyIsShutdownFromOnLoop(t *testing.T) {
	c := NewCli()
	c.logOut = &syncBuffer{}
	loops := 0
	shutdown := false

	done := runLoopAsync(t, c, CliRunLoop{
		OnLoop: func() {
			loops++
			if loops == 2 {
				c.IsShutdown = true
			}
		},
		OnShutdown: func() { shutdown = true },
	})
	waitDone(t, done, 2*time.Second)

	assert.Equal(t, 2, loops)
	assert.True(t, shutdown)
	assert.True(t, c.IsShuttingDown())
}

func TestRunLoopRecoversOnShutdownPanic(t *testing.T) {
	c := NewCli()
	out := &syncBuffer{}
	c.logOut = out

	done := runLoopAsync(t, c, CliRunLoop{
		OnLoop:     func() { c.Shutdown() },
		OnShutdown: func() { panic("boom") },
	})
	waitDone(t, done, 2*time.Second)

	assert.Contains(t, out.String(), "Panic detected in OnShutdown: boom")
}

func TestRunLoopOnLoopPanicPropagates(t *testing.T) {
	c := NewCli()
	c.logOut = &syncBuffer{}

	assert.PanicsWithValue(t, "loop failed", func() {
		c.RunLoop(CliRunLoop{OnLoop: func() { panic("loop failed") }})
	})
	// The loop state is cleaned up, so Shutdown is a no-op afterwards.
	c.runMu.Lock()
	assert.Nil(t, c.cancelRun)
	c.runMu.Unlock()
}

func TestRunLoopWithoutOnLoopWaitsForShutdown(t *testing.T) {
	c := NewCli()
	c.logOut = &syncBuffer{}
	var shutdown atomic.Bool

	done := runLoopAsync(t, c, CliRunLoop{OnShutdown: func() { shutdown.Store(true) }})
	select {
	case <-done:
		t.Fatal("RunLoop without OnLoop returned before shutdown")
	case <-time.After(50 * time.Millisecond):
	}
	c.Shutdown()
	waitDone(t, done, 2*time.Second)
	assert.True(t, shutdown.Load())
}

func TestRunLoopCanRunAgain(t *testing.T) {
	c := NewCli()
	c.logOut = &syncBuffer{}

	for i := 0; i < 2; i++ {
		var loops atomic.Int32
		done := runLoopAsync(t, c, CliRunLoop{OnLoop: func() {
			if loops.Add(1) == 2 {
				c.Shutdown()
			}
		}})
		waitDone(t, done, 2*time.Second)
		require.Equal(t, int32(2), loops.Load(), "run %d", i)
	}
}

// Config files that the caller never loaded are loaded before the first
// OnLoop, and ReloadConfig during the loop never does a first load.
func TestRunLoopLoadsConfigBeforeFirstOnLoop(t *testing.T) {
	path := writeConfig(t, testConfig)
	c := NewCliWithConfig(CliOptions{ConfigFile: []string{path}})
	t.Cleanup(func() { _ = c.Close() })
	c.logOut = &syncBuffer{}

	var first string
	loops := 0
	done := runLoopAsync(t, c, CliRunLoop{OnLoop: func() {
		loops++
		if loops == 1 {
			first = c.Config.GetString("database.hostname")
			assert.NoError(t, c.ReloadConfig())
			c.Shutdown()
		}
	}})
	waitDone(t, done, 2*time.Second)
	assert.Equal(t, "127.0.0.1", first)
}

func TestReloadConfigFirstLoadDuringLoop(t *testing.T) {
	path := filepath.Join(t.TempDir(), "main.conf")
	c := NewCliWithConfig(CliOptions{ConfigFile: []string{path}})
	t.Cleanup(func() { _ = c.Close() })
	out := &syncBuffer{}
	c.logOut = out

	// A reader that runs during the whole loop (run with -race).
	stop := make(chan struct{})
	readerDone := make(chan struct{})
	go func() {
		defer close(readerDone)
		for {
			select {
			case <-stop:
				return
			default:
				_ = c.Config.GetString("database.hostname")
			}
		}
	}()

	var err error
	done := runLoopAsync(t, c, CliRunLoop{OnLoop: func() {
		if writeErr := os.WriteFile(path, []byte(testConfig), 0o600); writeErr != nil {
			t.Error(writeErr)
		}
		err = c.ReloadConfig()
		c.Shutdown()
	}})
	waitDone(t, done, 2*time.Second)
	close(stop)
	<-readerDone

	assert.Contains(t, out.String(), "Failed to load configuration", "initial load failure is logged")
	assert.NoError(t, err)
	assert.Equal(t, "127.0.0.1", c.Config.GetString("database.hostname"))
}
