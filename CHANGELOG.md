# Changelog

## v1.2.0 (unreleased)

Security and reliability fixes from the code review/security audit of v1.1.0. The public API
stays source compatible; the behaviour changes are listed below.

### Fixed

- **Daemon start no longer forks endlessly or panics.** The start command used to drop the
  first argument (`./app port=8080 start` ran `./app start` again, forever) and panicked with no
  arguments. The daemon is now started with all arguments except the start command, and with the
  service command last, so it always runs the service command.
- **Stop never signals the wrong process.** The daemon holds an exclusive lock on its PID file
  while it runs. Stop only signals the process that holds the lock; a PID file nobody holds
  (daemon crashed, PID reused by another process) is treated as stale and cleared without
  signalling anything. PIDs `<= 1`, non-numeric content and the caller's own PID are rejected, so
  a corrupted file can no longer turn into `kill(-1)` or `kill(0)`.
- **No duplicate or orphan daemons.** Start refuses to run while a daemon holds the lock, and the
  daemon itself re-checks under the lock, so two concurrent starts cannot both succeed. The daemon
  writes its own PID file and reports readiness to the start command through a pipe; if it cannot
  (for example the PID file cannot be written) start reports the error and nothing is left
  running. Stop now waits for the daemon to exit (`CliOptions.StopTimeout`, default 30s) instead
  of deleting the PID file while the daemon is still shutting down.
- **`OnShutdown` runs after `OnLoop`, not concurrently with it.** SIGINT/SIGTERM now stop the loop;
  the `OnLoop` call in progress finishes, then `OnShutdown` runs, then `RunLoop` returns. The
  misuse of `sync.WaitGroup` (concurrent `Add`/`Wait`) is gone.
- **SIGHUP reload is race free and no longer leaks file watchers.** The configuration is validated
  and re-read into the same `*goconfig.Config` (`Config.Reload`) instead of replacing `c.Config`
  with a new instance (which leaked one fsnotify watcher and goroutine per SIGHUP). Reloads are
  serialised; a file that fails to parse leaves the current values in place.
- **No data race on the shutdown flag.** The state is reset before the signal handlers are
  registered and kept in an atomic; the signal handlers and goroutines are released when
  `RunLoop` returns.
- PID and log file paths are built with `filepath.Join`, so a `RuntimePath` without a trailing
  slash works.
- The daemon is started from `os.Executable()` (no `PATH` lookup), keeping `argv[0]` so the daemon
  uses the same PID/log file names when the binary is run through a symlink.
- `Log` writes each line in a single write, so lines from concurrent goroutines no longer mix.
- Example `random_string` validates `length` (1..4096) and uses `crypto/rand`.

### Changed (behaviour)

- **`Run` returns an error for an unknown command** (`*CommandNotFoundError`, matching
  `errors.Is(err, ErrCommandNotFound)`), with the text v1.1.0 printed: `Command 'x' not found`.
  `Run` no longer prints it itself, so callers that print the returned error show the same line
  as before. `Run` also returns the start/stop errors (`ErrDaemonRunning`, `ErrDaemonNotRunning`,
  ...) instead of only printing them.
- **`TimeLoop` minimum is really 2 seconds.** The check compared against 2 nanoseconds. Values
  below `MinTimeLoop` (2s), including zero, now become 2s; 2s and above are unchanged.
- **`RunLoop` returns after a shutdown signal instead of calling `os.Exit(0)`.** Code after
  `RunLoop` and deferred functions in the handler now run on shutdown. A second SIGINT/SIGTERM
  uses the default signal action, so it terminates a hung `OnShutdown`.
- `RunLoop` with a nil `OnLoop` waits for the shutdown (it used to return immediately).
- Stop waits for the daemon to exit and prints `Stopping daemon (pid N)...` / `Daemon stopped.`;
  start prints `Daemon started (pid N), log: <file>`.
- The PID file is emptied, not deleted, when the daemon ends (deleting a lock file would let two
  daemons lock different files). New runtime directories are created `0750`, new PID/log files
  `0640`; the PID file is opened with `O_NOFOLLOW`.
- `StartService` panics when `command` and `startCmd` are the same.
- Daemon mode requires Linux, macOS or a BSD. On other platforms the package now compiles and
  start/stop return `ErrDaemonUnsupported`.

### Added

- `Cli.Shutdown()` and `Cli.IsShuttingDown()` (safe from any goroutine).
- `Cli.TryLoadConfig() error`, `Cli.ReloadConfig() error`, `Cli.Close() error`.
- `CliOptions.StopTimeout`, `DefaultStopTimeout`, `MinTimeLoop`.
- `ErrCommandNotFound`, `CommandNotFoundError`, `ErrDaemonRunning`, `ErrDaemonNotRunning`,
  `ErrDaemonUnsupported`.

### Deprecated

- `Cli.IsShutdown`: only safe inside `OnLoop`/`OnShutdown` or after `RunLoop` returns. Use
  `IsShuttingDown()` / `Shutdown()`.

### Removed

- The compiled `example/example` binary and `example/runtime/main.log` from the repository;
  added `.gitignore`.

### Tests

- Replaced the placeholder tests (and `TestListen`, which swallowed every panic) with regression
  tests for the issues above, including real SIGTERM/SIGINT/SIGHUP handling and an end-to-end
  daemon start/stop that runs the test binary as the daemon. `go vet ./...` and
  `go test -race ./...` pass.

### Upgrading

- Stop daemons started by v1.1.0 with the v1.1.0 binary before deploying v1.2.0: they do not hold
  the PID file lock, so the new stop command treats their PID file as stale and will not signal
  them.
- Programs that want a non-zero exit code for an unknown command should `os.Exit(1)` when `Run`
  returns an error.
- Still uses go-config v0.0.5. Its `Reload` clears the values before re-reading; go-cli validates
  the files first, but the go-config file watcher (which also reloads on every write) is unchanged.
