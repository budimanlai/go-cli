package gocli

import (
	"context"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"
)

// MinTimeLoop is the smallest interval RunLoop accepts; smaller
// CliRunLoop.TimeLoop values (including zero) are raised to it.
const MinTimeLoop = 2 * time.Second

// minTimeLoop is MinTimeLoop, lowered by the tests to keep them fast.
var minTimeLoop = MinTimeLoop

func normalizeTimeLoop(d, min time.Duration) time.Duration {
	if d < min {
		return min
	}
	return d
}

// Shutdown asks the RunLoop in progress to stop: the loop finishes the current
// OnLoop call, then OnShutdown runs and RunLoop returns. It is safe to call
// from any goroutine and more than once. It has no effect on a RunLoop that
// starts after the call.
func (c *Cli) Shutdown() {
	c.shutdown.Store(true)

	c.runMu.Lock()
	cancel := c.cancelRun
	c.runMu.Unlock()

	if cancel != nil {
		cancel()
	}
}

// loopActive reports whether a RunLoop is in progress.
func (c *Cli) loopActive() bool {
	c.runMu.Lock()
	defer c.runMu.Unlock()
	return c.cancelRun != nil
}

// IsShuttingDown reports whether Shutdown was called or a termination signal
// was received during the current RunLoop. It is safe to call from any
// goroutine.
func (c *Cli) IsShuttingDown() bool { return c.shutdown.Load() }

// RunLoop starts the main loop for the CLI application and blocks until it is
// shut down.
//
// Parameters:
// - handler: A CliRunLoop struct containing the OnLoop and OnShutdown functions and the TimeLoop duration.
//
// OnLoop is called every TimeLoop (at least MinTimeLoop); the first call
// happens one interval after RunLoop starts. Calls never overlap.
//
// The first SIGINT or SIGTERM (or a call to Shutdown) stops the loop: the
// OnLoop call in progress is allowed to finish, then OnShutdown runs, then
// RunLoop returns to the caller (it no longer calls os.Exit). After the first
// signal the default signal behaviour is restored, so a second SIGINT/SIGTERM
// terminates the process if OnShutdown hangs.
//
// When config files are set and nobody loaded them yet, RunLoop loads them
// before the first OnLoop call. SIGHUP reloads the configuration with
// ReloadConfig, one reload at a time.
//
// When OnLoop is nil RunLoop just waits for the shutdown. A panic in OnLoop is
// not recovered; a panic in OnShutdown is recovered and logged.
//
// A Cli runs at most one RunLoop at a time.
func (c *Cli) RunLoop(handler CliRunLoop) {
	interval := normalizeTimeLoop(handler.TimeLoop, minTimeLoop)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Load the configuration now if nobody did: the first load is not safe
	// against concurrent reads, so it must not happen later (on SIGHUP)
	// while OnLoop may be reading c.Config.
	if len(c.configFile) > 0 && !c.loaded.Load() {
		if err := c.TryLoadConfig(); err != nil {
			c.Log("Failed to load configuration:", err)
		}
	}

	// Reset the state before any signal can be delivered, so a signal received
	// right after registration is never lost.
	c.IsShutdown = false
	c.runMu.Lock()
	c.shutdown.Store(false)
	c.cancelRun = cancel
	c.runMu.Unlock()
	defer func() {
		c.runMu.Lock()
		c.cancelRun = nil
		c.runMu.Unlock()
	}()

	stopSignals := c.listenSignal()
	defer stopSignals()

	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
		case <-ticker.C:
		}
		if ctx.Err() != nil {
			break
		}

		if handler.OnLoop != nil {
			handler.OnLoop()
		}

		// Legacy: OnLoop may stop the loop by setting c.IsShutdown.
		if c.IsShutdown {
			break
		}
	}

	c.shutdown.Store(true)
	c.IsShutdown = true
	c.Log("Waiting shutdown")

	if handler.OnShutdown != nil {
		c.runOnShutdown(handler.OnShutdown)
	}
}

func (c *Cli) runOnShutdown(fn func()) {
	defer func() {
		if r := recover(); r != nil {
			c.Log("Panic detected in OnShutdown:", r)
		}
	}()
	c.Log("Start shutdown...")
	fn()
	c.Log("Shutdown done...")
}

// listenSignal handles SIGINT/SIGTERM (shutdown) and SIGHUP (config reload)
// until the returned function is called. The returned function unregisters
// the signals and waits for the helper goroutines to exit.
func (c *Cli) listenSignal() func() {
	termCh := make(chan os.Signal, 1)
	signal.Notify(termCh, syscall.SIGINT, syscall.SIGTERM)
	hupCh := make(chan os.Signal, 1)
	signal.Notify(hupCh, syscall.SIGHUP)

	done := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(2)

	go func() {
		defer wg.Done()
		select {
		case sig := <-termCh:
			// Restore the default behaviour so a second signal can still
			// terminate the process if OnShutdown hangs.
			signal.Stop(termCh)
			c.Log("Shutdown signal received:", sig)
			c.Shutdown()
		case <-done:
		}
	}()

	go func() {
		defer wg.Done()
		for {
			select {
			case <-hupCh:
				c.Log("Configuration reload signal received.")
				if err := c.ReloadConfig(); err != nil {
					c.Log("Failed to load configuration:", err)
					continue
				}
				c.Log("Configuration successfully reloaded.")
			case <-done:
				return
			}
		}
	}()

	return func() {
		signal.Stop(termCh)
		signal.Stop(hupCh)
		close(done)
		wg.Wait()
	}
}
