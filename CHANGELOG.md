# Changelog

## v1.2.1 (2026-12-30)

### Changed

- Dependency `github.com/budimanlai/go-args` upgraded to v0.0.3 (security audit fixes:
  per-argument parsing, no parameter injection or value truncation). Argument forms used by
  go-cli (`run`, `start`, `stop`, `key=value`, `--key=value`, `--version`, `-v`) parse the same
  as before.

## v1.2.0 (2026-12-30)

Security and reliability fixes from the code review/security audit of v1.1.0. The public API
stays source compatible; the behaviour changes are listed below.

### Fixed

- **Daemon start no longer forks endlessly or panics.** The start command used to drop the
  first argument (`./app port=8080 start` ran `./app start` again, forever) and panicked with no
  arguments. The daemon is now started with all arguments except the start command, and with the
  service command last, so it always runs the service command.
- **Stop never signals the wrong process.** The daemon holds an exclusive lock on its PID file
  while it runs. Stop only signals the process that holds the lock. A PID file nobody holds is
  cleared only when its PID is proven dead (process gone, or on Linux started after the file was
  written, i.e. the PID was reused); a live process in it is never signalled unless it is verified
  as a v1.1.0 daemon of this binary (see Upgrading). PIDs `<= 1`, non-numeric content and the caller's own PID are rejected, so
  a corrupted file can no longer turn into `kill(-1)` or `kill(0)`.
- **No duplicate or orphan daemons.** Start refuses to run while a daemon holds the lock, or while
  the PID file names a live process without a lock (a v1.1.0 daemon), and the daemon itself
  re-checks under the lock, so two concurrent starts cannot both succeed. The short lock probes
  made by start/stop no longer make a concurrent start fail with "already running (pid 0)"; an
  unreadable PID is reported as "pid unknown". The daemon
  writes its own PID file and reports readiness to the start command through a pipe; if it cannot
  (for example the PID file cannot be written) start reports the error and nothing is left
  running. Stop now waits for the daemon to exit (`CliOptions.StopTimeout`, default 30s) instead
  of deleting the PID file while the daemon is still shutting down.
- **`OnShutdown` runs after `OnLoop`, not concurrently with it.** SIGINT/SIGTERM now stop the loop;
  the `OnLoop` call in progress finishes, then `OnShutdown` runs, then `RunLoop` returns. The
  misuse of `sync.WaitGroup` (concurrent `Add`/`Wait`) is gone.
- **SIGHUP reload is race free and no longer leaks file watchers.** The configuration is re-read
  into the same `*goconfig.Config` (`Config.Reload`) instead of replacing `c.Config` with a new
  instance (which leaked one fsnotify watcher and goroutine per SIGHUP). Reloads are serialised.
  With go-config v0.0.6, `Open` and `Reload` parse into a new map and swap it in under the config
  lock, and a file that fails to parse leaves the current values in place. Loading (first load
  included) is therefore safe while `OnLoop` or other goroutines read `c.Config`. With v0.0.5 the
  first load filled the map without the lock ("concurrent map read and map write").
  `LoadConfig`/`TryLoadConfig` called again once loaded do a `Reload`.
- **No data race on the shutdown flag.** The state is reset before the signal handlers are
  registered and kept in an atomic; the signal handlers and goroutines are released when
  `RunLoop` returns.
- The Linux process start time no longer overflows after ~2.9 years of uptime (which disabled the
  PID-reuse check), and two concurrent starts no longer report a starting daemon as a lock-less
  legacy one (the PID file is inspected while holding its lock).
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
- `RunLoop` loads the configured files before the first `OnLoop` when nobody loaded them (a
  failure is logged).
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
  `ErrDaemonUnsupported`, `ErrLegacyDaemon`, `LegacyDaemonError`.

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

- **Run `stop` with the old (v1.1.0) binary before deploying v1.2.0.** v1.1.0 daemons do not hold
  the PID file lock. If one is still running, v1.2.0 `start` refuses with `*LegacyDaemonError`
  ("legacy daemon pid N is running without the PID file lock: stop it with the old binary or kill
  it manually") instead of starting a second daemon. v1.2.0 `stop` stops it only when it is
  verified as this binary's daemon. On Linux three checks must pass. It must be a session leader
  (`sid == pid` in `/proc/<pid>/stat`, because v1.1.0 called `setsid`). Its start time must be no
  later than the PID file's mtime (plus 5 minutes of clock slack). Its `/proc/<pid>/exe` or
  `argv[0]` must match this binary. Otherwise `stop` returns the same error and leaves the process
  and the PID file untouched.
- A foreground `run` of the same binary (for example under supervisor, which does not call
  `setsid`) is never signalled, even if its PID matches a stale PID file. It is not a session
  leader, so the PID counts as reused. The parent PID is not used as a check because orphaned
  daemons are adopted by subreapers (`systemd --user`, container inits), not always by PID 1.
  Under a manager that does call `setsid` (systemd services) only the start-time check protects a
  foreground `run`.
- macOS/BSD: the session and start time of another process are not read, so a live process in an
  unlocked PID file is never verified. `start`/`stop` always refuse with `*LegacyDaemonError`,
  even for a real v1.1.0 daemon or for a PID reused after a daemon was killed with SIGKILL. Stop it
  with the old binary, kill it manually, or remove the checked PID file. Zombies count as alive
  there.
- The PID file is named after the binary name used to invoke it. A new version invoked under a
  different name (for example `app-1.2.0` instead of `app-1.1.0`) uses a different PID file and
  cannot see the old daemon; stop that one with the old binary.
- Programs that want a non-zero exit code for an unknown command should `os.Exit(1)` when `Run`
  returns an error.
- **go-config is now v0.0.6** (from v0.0.5); see its CHANGELOG. Notes for go-cli users:
  - An INI `include` that points outside the main file's directory, an include cycle, or nesting
    deeper than 10 levels now makes `Open` fail. Since `LoadConfig` (and `AutoLoadConfig`) panic on
    error, the service will not start. Check `grep -rnE '^\s*include\s' <config dir>` before
    deploying. JSON configs are not affected.
  - JSON `null` no longer creates a key (it used to be the string `"<nil>"`). Large JSON integers
    are kept exact instead of scientific notation. INI keys/sections containing `-` are now parsed.
  - `"t"`/`"f"` stay strings in `GetAllAsInterface`/`MapToStruct*`; `GetBool` still accepts them.
  - A failed `Open`/`Reload` keeps the previous values. The file watcher also survives atomic saves
    and symlink swaps.
  - go-api-common (JSON `config/main.json`, read only with `GetString`/`GetStringOr`/`GetIntOr`) reads
    the same 72 keys with identical values under v0.0.5 and v0.0.6.
