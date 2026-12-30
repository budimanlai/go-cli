package gocli

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	goargs "github.com/Volta-Global/go-args"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNewCliDefaults(t *testing.T) {
	cli := NewCli()
	require.NotNil(t, cli)
	assert.NotNil(t, cli.Config)
	assert.NotNil(t, cli.Args)
	assert.False(t, cli.IsShutdown)
	assert.False(t, cli.IsShuttingDown())
	assert.Equal(t, "runtime/", cli.RuntimePath())

	bin := filepath.Base(os.Args[0])
	assert.Equal(t, filepath.Join("runtime", bin+".pid"), cli.pidFile)
	assert.Equal(t, filepath.Join("runtime", bin+".log"), cli.logFile)
	assert.Equal(t, DefaultStopTimeout, cli.stopTimeout)
	assert.Contains(t, cli.handler, "version")
	assert.Contains(t, cli.handler, "v")
}

// A RuntimePath without a trailing slash used to produce "runtimebinary.pid"
// next to the directory instead of inside it.
func TestNewCliWithConfigRuntimePathWithoutSlash(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "rt")
	cli := NewCliWithConfig(CliOptions{RuntimePath: dir, StopTimeout: 5 * time.Second})

	bin := filepath.Base(os.Args[0])
	assert.Equal(t, dir, cli.RuntimePath())
	assert.Equal(t, filepath.Join(dir, bin+".pid"), cli.pidFile)
	assert.Equal(t, filepath.Join(dir, bin+".log"), cli.logFile)
	assert.Equal(t, 5*time.Second, cli.stopTimeout)
}

func TestNewCliWithConfigAutoLoad(t *testing.T) {
	path := writeConfig(t, testConfig)
	cli := NewCliWithConfig(CliOptions{ConfigFile: []string{path}, AutoLoadConfig: true})
	t.Cleanup(func() { _ = cli.Close() })

	assert.Equal(t, "127.0.0.1", cli.Config.GetString("database.hostname"))
}

func TestLoadConfig(t *testing.T) {
	path := writeConfig(t, testConfig)
	cli := NewCliWithConfig(CliOptions{ConfigFile: []string{path}})
	t.Cleanup(func() { _ = cli.Close() })

	assert.Equal(t, "", cli.Config.GetString("database.hostname"), "not loaded before LoadConfig")
	cli.LoadConfig()
	assert.Equal(t, "127.0.0.1", cli.Config.GetString("database.hostname"))
	assert.Equal(t, 3306, cli.Config.GetInt("database.port"))
}

func TestLoadConfigMissingFile(t *testing.T) {
	cli := NewCliWithConfig(CliOptions{ConfigFile: []string{filepath.Join(t.TempDir(), "missing.conf")}})

	assert.Error(t, cli.TryLoadConfig())
	assert.Panics(t, func() { cli.LoadConfig() })
}

func TestLoadConfigWithoutFileIsNoop(t *testing.T) {
	cli := NewCli()
	assert.NoError(t, cli.TryLoadConfig())
	assert.Error(t, cli.ReloadConfig(), "reload needs a config file")
}

func TestReloadConfigKeepsInstanceAndLoadsOnFirstUse(t *testing.T) {
	path := writeConfig(t, testConfig)
	cli := NewCliWithConfig(CliOptions{ConfigFile: []string{path}})
	t.Cleanup(func() { _ = cli.Close() })
	before := cli.Config

	// First reload opens the config.
	require.NoError(t, cli.ReloadConfig())
	assert.Equal(t, "127.0.0.1", cli.Config.GetString("database.hostname"))

	// Later reloads re-read into the same instance (no new watcher).
	require.NoError(t, cli.ReloadConfig())
	assert.Same(t, before, cli.Config)
	assert.Equal(t, "127.0.0.1", cli.Config.GetString("database.hostname"))
}

func TestReloadConfigInvalidFileKeepsValues(t *testing.T) {
	path := filepath.Join(t.TempDir(), "main.json")
	require.NoError(t, os.WriteFile(path, []byte(`{"database":{"hostname":"127.0.0.1"}}`), 0o600))
	cli := NewCliWithConfig(CliOptions{ConfigFile: []string{path}})
	cli.LoadConfig()
	t.Cleanup(func() { _ = cli.Close() })
	before := cli.Config

	// A broken file: the reload fails and the current values stay
	// (go-config v0.0.6 parses into a new map before swapping it in).
	require.NoError(t, os.WriteFile(path, []byte(`{"database":`), 0o600))
	assert.Error(t, cli.ReloadConfig())
	assert.Same(t, before, cli.Config)
	assert.Equal(t, "127.0.0.1", cli.Config.GetString("database.hostname"))

	require.NoError(t, os.WriteFile(path, []byte(`{"database":{"hostname":"10.0.0.1"}}`), 0o600))
	require.NoError(t, cli.ReloadConfig())
	assert.Equal(t, "10.0.0.1", cli.Config.GetString("database.hostname"))
}

// The first load can run while other goroutines already read c.Config (the
// race the audit found with go-config v0.0.5; run with -race).
func TestFirstLoadWithConcurrentReads(t *testing.T) {
	path := writeConfig(t, testConfig)
	cli := NewCliWithConfig(CliOptions{ConfigFile: []string{path}})
	t.Cleanup(func() { _ = cli.Close() })

	stop := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
					if v := cli.Config.GetString("database.hostname"); v != "" && v != "127.0.0.1" {
						t.Errorf("unexpected value %q", v)
					}
				}
			}
		}()
	}
	time.Sleep(5 * time.Millisecond)
	require.NoError(t, cli.TryLoadConfig())
	time.Sleep(5 * time.Millisecond)
	close(stop)
	wg.Wait()

	assert.Equal(t, "127.0.0.1", cli.Config.GetString("database.hostname"))
}

func TestAddCommandAndAliasRunBoth(t *testing.T) {
	cli := NewCli()
	calls := 0
	cli.AddCommandAndAlias("test", "t", func(c *Cli) { calls++ })

	for _, name := range []string{"test", "t"} {
		cli.Args = &goargs.Args{Command: name}
		require.NoError(t, cli.Run(), name)
	}
	assert.Equal(t, 2, calls)
}

func TestRunExecutesHandler(t *testing.T) {
	cli := NewCli()
	var got *Cli
	cli.AddCommand("test", func(c *Cli) { got = c })
	cli.Args = &goargs.Args{Command: "test"}

	require.NoError(t, cli.Run())
	assert.Same(t, cli, got)
}

func TestRunUnknownCommandReturnsError(t *testing.T) {
	cli := NewCli()
	cli.Args = &goargs.Args{Command: "nope"}

	err := cli.Run()
	require.Error(t, err)
	assert.True(t, errors.Is(err, ErrCommandNotFound))
	var nf *CommandNotFoundError
	require.True(t, errors.As(err, &nf))
	assert.Equal(t, "nope", nf.Command)
	// Same text v1.1.0 printed, so callers that print the error show the same line.
	assert.Equal(t, "Command 'nope' not found", err.Error())
}

func TestRunEmptyCommandReturnsError(t *testing.T) {
	cli := NewCli()
	cli.Args = &goargs.Args{}
	assertErrorIs(t, cli.Run(), ErrCommandNotFound)
}

func TestRunNilHandlerReturnsError(t *testing.T) {
	cli := NewCli()
	cli.AddCommand("nil", nil)
	cli.Args = &goargs.Args{Command: "nil"}
	assertErrorIs(t, cli.Run(), ErrCommandNotFound)
}

func TestRunReturnsBuiltinCommandError(t *testing.T) {
	cli := NewCliWithConfig(CliOptions{RuntimePath: t.TempDir()})
	cli.StopService("stop")
	cli.Args = &goargs.Args{Command: "stop"}

	err := cli.Run()
	if errors.Is(err, ErrDaemonUnsupported) {
		t.Skip("daemon not supported on this platform")
	}
	assertErrorIs(t, err, ErrDaemonNotRunning)

	// The error does not leak into the next command.
	cli.AddCommand("ok", func(c *Cli) {})
	cli.Args = &goargs.Args{Command: "ok"}
	assert.NoError(t, cli.Run())
}

var logLine = regexp.MustCompile(`^\[\d{4}-\d{2}-\d{2} \d{2}:\d{2}:\d{2}\] (.*)$`)

func TestLogFormat(t *testing.T) {
	cli := NewCli()
	out := &syncBuffer{}
	cli.logOut = out

	cli.Log("hello", 42)

	s := out.String()
	require.True(t, strings.HasSuffix(s, "\n"), "line must end with a newline: %q", s)
	m := logLine.FindStringSubmatch(strings.TrimSuffix(s, "\n"))
	require.NotNil(t, m, "unexpected log line %q", s)
	assert.Equal(t, "hello 42", m[1])
}

func TestLogConcurrentLinesDoNotInterleave(t *testing.T) {
	cli := NewCli()
	out := &syncBuffer{}
	cli.logOut = out

	const n = 50
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			cli.Log("message", i, strings.Repeat("x", 100))
		}(i)
	}
	wg.Wait()

	lines := strings.Split(strings.TrimSuffix(out.String(), "\n"), "\n")
	require.Len(t, lines, n)
	seen := map[string]bool{}
	for _, l := range lines {
		m := logLine.FindStringSubmatch(l)
		require.NotNil(t, m, "corrupted log line %q", l)
		seen[m[1]] = true
	}
	for i := 0; i < n; i++ {
		assert.True(t, seen[fmt.Sprintf("message %d %s", i, strings.Repeat("x", 100))], "missing line %d", i)
	}
}

// The first load is validated before c.Config is touched: a missing second
// file leaves it empty instead of half filled.
func TestTryLoadConfigFirstLoadIsValidated(t *testing.T) {
	path := writeConfig(t, testConfig)
	cli := NewCliWithConfig(CliOptions{ConfigFile: []string{path, filepath.Join(t.TempDir(), "missing.conf")}})
	t.Cleanup(func() { _ = cli.Close() })

	assert.Error(t, cli.TryLoadConfig())
	assert.Equal(t, "", cli.Config.GetString("database.hostname"))
	assert.False(t, cli.loaded.Load())
}

// Loading again once loaded is a locked reload, safe while other goroutines
// read c.Config (run with -race).
func TestTryLoadConfigAgainIsSafeWithConcurrentReads(t *testing.T) {
	path := writeConfig(t, testConfig)
	cli := NewCliWithConfig(CliOptions{ConfigFile: []string{path}})
	cli.LoadConfig()
	t.Cleanup(func() { _ = cli.Close() })
	before := cli.Config

	stop := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
					_ = cli.Config.GetString("database.hostname")
				}
			}
		}()
	}
	for i := 0; i < 20; i++ {
		require.NoError(t, cli.TryLoadConfig())
		require.NoError(t, cli.ReloadConfig())
	}
	close(stop)
	wg.Wait()

	assert.Same(t, before, cli.Config)
	assert.Equal(t, "127.0.0.1", cli.Config.GetString("database.hostname"))
}
