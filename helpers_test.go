package gocli

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

// When testAppEnv is set the test binary behaves as a small go-cli
// application instead of running the tests. The daemon tests start it through
// the real start command.
const (
	testAppEnv        = "GOCLI_TEST_APP"
	testAppRuntimeEnv = "GOCLI_TEST_APP_RUNTIME"
)

func TestMain(m *testing.M) {
	if os.Getenv(testAppEnv) != "" {
		os.Exit(runTestApp())
	}
	// Keep RunLoop tests fast; the production minimum is tested separately.
	minTimeLoop = 10 * time.Millisecond
	os.Exit(m.Run())
}

// runTestApp mirrors the example app: "run" is the service, "mulai" starts it
// as a daemon and "berhenti" stops it. Marker files in the runtime directory
// let the tests observe what happened inside the daemon.
func runTestApp() int {
	minTimeLoop = 10 * time.Millisecond
	rt := os.Getenv(testAppRuntimeEnv)
	mark := func(name, content string) {
		_ = os.WriteFile(filepath.Join(rt, name), []byte(content), 0o600)
	}

	c := NewCliWithConfig(CliOptions{RuntimePath: rt, StopTimeout: 10 * time.Second})
	c.StartService("run", "mulai", func(c *Cli) {
		mark("args", c.Args.Command+" "+c.Args.GetString("port"))
		loops := 0
		c.RunLoop(CliRunLoop{
			TimeLoop: 20 * time.Millisecond,
			OnLoop: func() {
				loops++
				if loops == 1 {
					mark("loop", "1")
				}
			},
			OnShutdown: func() {
				time.Sleep(200 * time.Millisecond) // the stop command must wait for this
				mark("shutdown", "1")
			},
		})
		mark("returned", "1") // RunLoop returned instead of calling os.Exit
	})
	c.StopService("berhenti")

	if err := c.Run(); err != nil {
		fmt.Println(err)
		return 1
	}
	return 0
}

// newCliWithArgs builds a Cli as if the binary had been run with args. It
// keeps os.Args[0] so the PID file name matches the one the daemon computes.
func newCliWithArgs(t *testing.T, opts CliOptions, args ...string) *Cli {
	t.Helper()
	old := os.Args
	os.Args = append([]string{old[0]}, args...)
	defer func() { os.Args = old }()
	return NewCliWithConfig(opts)
}

// syncBuffer is a bytes.Buffer safe for concurrent writers and readers.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// waitFor polls cond until it is true or the timeout expires.
func waitFor(t *testing.T, timeout time.Duration, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out after %s waiting for %s", timeout, what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func writeConfig(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "main.conf")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

const testConfig = "[database]\nhostname=127.0.0.1\nport=3306\n"

// assertErrorIs is assert.ErrorIs, which the pinned testify v1.5.1 lacks.
func assertErrorIs(t *testing.T, err, target error, msgAndArgs ...interface{}) bool {
	t.Helper()
	if errors.Is(err, target) {
		return true
	}
	t.Errorf("error %v is not %v %v", err, target, msgAndArgs)
	return false
}
