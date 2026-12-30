# Go-CLI

[![Go Version](https://img.shields.io/badge/Go-1.23-blue.svg)](https://golang.org/)
[![Go Reference](https://pkg.go.dev/badge/github.com/Volta-Global/go-cli.svg)](https://pkg.go.dev/github.com/Volta-Global/go-cli)
![License](https://img.shields.io/badge/License-MIT-green.svg)

Go-CLI is a powerful and easy-to-use library for creating command-line interface (CLI) applications in Go. This library provides comprehensive features to simplify CLI development, including argument parsing, sub-commands, configuration management and background services (daemon start/stop with a locked PID file).

## Features

- 🚀 **Easy CLI Creation**: Simple API to create CLI applications quickly
- 📝 **Argument Parsing**: Built-in support for command-line arguments and options
- 🔧 **Configuration Management**: Load configuration from files with hot-reload support
- 🏃 **Sub-commands**: Support for multiple commands and aliases
- 🔄 **Background Services**: Run services with graceful shutdown
- 📊 **Logging**: Timestamped logging, one complete line per call
- 🛡️ **Signal Handling**: SIGINT/SIGTERM graceful shutdown, SIGHUP config reload
- 🔧 **Runtime Management**: Locked PID file, single daemon instance, safe stop

## Installation

```bash
go get github.com/Volta-Global/go-cli
```

## Dependencies

- `github.com/Volta-Global/go-args v0.0.2` - Command-line argument parsing
- `github.com/Volta-Global/go-config v0.0.5` - Configuration management

## Quick Start

### Basic CLI Application

```go
package main

import (
    "fmt"
    "os"

    gocli "github.com/Volta-Global/go-cli"
)

func main() {
    // Create a new CLI instance
    cli := gocli.NewCli()
    
    // Add a simple command
    cli.AddCommand("hello", func(c *gocli.Cli) {
        c.Log("Hello, World!")
    })
    
    // Run the CLI. Run returns an error for an unknown command
    // ("Command 'x' not found") and when the start/stop commands fail.
    if err := cli.Run(); err != nil {
        fmt.Println(err.Error())
        os.Exit(1)
    }
}
```

### Advanced CLI with Configuration

```go
package main

import (
    "fmt"
    "os"

    gocli "github.com/Volta-Global/go-cli"
    "github.com/Volta-Global/go-cli/example/commands"
)

func main() {
    cli := gocli.NewCliWithConfig(gocli.CliOptions{
        AppName:     "My CLI App",
        Version:     "1.0.0",
        ConfigFile:  []string{"config/main.conf"},
        RuntimePath: "runtime/",
    })

    // Add commands
    cli.AddCommand("random_string", commands.RandomString)
    cli.AddCommand("world", commands.World)
    cli.AddCommand("clean_log", commands.Clearlog)
    
    // Add commands with aliases
    cli.AddCommandAndAlias("status", "s", func(c *gocli.Cli) {
        c.Log("Application is running")
    })
    
    // "run" runs the service in the foreground (e.g. under supervisor/systemd),
    // "mulai" starts "run" as a background daemon, "stop" stops that daemon.
    cli.StartService("run", "mulai", commands.Listen)
    cli.StopService("stop")

    if err := cli.Run(); err != nil {
        fmt.Println(err.Error())
        os.Exit(1)
    }
}
```

### Background Service with Loop

```go
func Listen(c *gocli.Cli) {
    handler := gocli.CliRunLoop{
        OnLoop: func() {
            c.Log("Service is running...")
            // Your service logic here
        },
        OnShutdown: func() {
            c.Log("Service shutting down...")
            // Cleanup logic here
        },
        TimeLoop: 5 * time.Second, // Run every 5 seconds (minimum 2 seconds)
    }
    
    c.RunLoop(handler) // returns after OnShutdown has run
    // code here runs on shutdown too (deferred cleanup, final logs, ...)
}
```

`RunLoop` behaviour:

- `OnLoop` runs every `TimeLoop`; values below `gocli.MinTimeLoop` (2 seconds), including zero, are raised to 2 seconds. The first call happens one interval after `RunLoop` starts and calls never overlap.
- The first SIGINT/SIGTERM (or `c.Shutdown()`) stops the loop: the `OnLoop` call in progress finishes, then `OnShutdown` runs, then `RunLoop` **returns** (it does not call `os.Exit`). A second SIGINT/SIGTERM uses the default signal action, so it terminates a hung `OnShutdown`.
- If config files are set and were never loaded, `RunLoop` loads them before the first `OnLoop` call (a failure is logged).
- SIGHUP calls `c.ReloadConfig()`: the files are validated first and re-read into the same `c.Config` under its lock, which stays safe to read from `OnLoop`. If the configuration was never loaded (the initial load failed), SIGHUP does not load it and logs `configuration was never loaded`; fix the file and restart.
- `c.IsShuttingDown()` and `c.Shutdown()` are safe from any goroutine. The `IsShutdown` field is deprecated; it is only safe inside `OnLoop`/`OnShutdown` (setting it to `true` in `OnLoop` still stops the loop).
- A panic in `OnShutdown` is recovered and logged; a panic in `OnLoop` is not recovered.

### Daemon mode

`StartService(command, startCmd, handler)` registers two commands:

- `command` runs `handler` in the foreground. This is what supervisor/systemd should run; it does not touch the PID file.
- `startCmd` starts `command` as a detached daemon (`setsid`) and waits until it is ready. Arguments are forwarded, e.g. `./app port=8080 start` runs `./app port=8080 run`. Output goes to `<RuntimePath>/<binary>.log`.

The daemon writes its PID to `<RuntimePath>/<binary>.pid` and holds an exclusive lock on it while it runs:

- a second `startCmd` fails with `gocli.ErrDaemonRunning` while the daemon runs;
- `StopService(stopCmd)` sends SIGTERM only to the process holding the lock, then waits up to `CliOptions.StopTimeout` (default 30s) for it to exit. With no lock holder it returns `gocli.ErrDaemonNotRunning` (see below for v1.1.0 daemons);
- when the daemon ends the PID file is emptied, not deleted.

One daemon per binary name and runtime directory. Daemon mode is available on Linux, macOS and the BSDs; elsewhere start/stop return `gocli.ErrDaemonUnsupported`.

**Upgrading from v1.1.0:** run `stop` with the **old** binary before deploying the new one. Daemons started by v1.1.0 do not hold the lock. As a safety net the new binary never starts a second daemon next to one: if the PID file is not locked but names a live process, `start` refuses with `gocli.ErrLegacyDaemon` ("legacy daemon pid N is running without the PID file lock: stop it with the old binary or kill it manually"). `stop` only stops such a process when it is verified as this binary's daemon. On Linux three checks must pass. It must be a session leader (`sid == pid` in `/proc/<pid>/stat`, because the start command calls `setsid`). Its start time must be no later than the PID file's write time. Its executable or `argv[0]` must match this binary. Otherwise, and always on macOS/BSD, `stop` returns the same error and leaves the process and the PID file alone. The PID file is named after the binary name used to invoke it, so a new version invoked under another name (for example a versioned symlink) does not see the old daemon at all; stop it with the old binary.

A PID file nobody holds the lock on is only cleared when its PID is proven dead. That means the process is gone, or on Linux the PID was reused: the process is not a session leader, or it started after the file was written. A foreground `run` of the same binary started by supervisor (which does not call `setsid`) is therefore never signalled, even if it happens to get the PID of a stale PID file. The parent PID is not checked: an orphaned daemon is adopted by the nearest subreaper (`systemd --user`, a container init, ...), not always by PID 1. Process managers that do call `setsid`, such as systemd services, make a foreground `run` a session leader. For those, only the start-time check (5 minutes of slack) protects it.

**macOS/BSD:** the start time and session of another process are not read on these platforms, so a live process in an unlocked PID file is never verified. `start` and `stop` always refuse with `gocli.ErrLegacyDaemon` and leave it alone, even when it really is a v1.1.0 daemon, or an unrelated process that reused the PID after a daemon was killed with SIGKILL. Stop it with the old binary, kill it manually, or remove the PID file once you have checked the process. Zombie processes also count as alive there.

## API Reference

### Core Types

#### `Cli` struct
The main CLI application instance.

#### `CliOptions` struct
Configuration options for CLI initialization:
```go
type CliOptions struct {
    AppName        string        // Application name
    Version        string        // Application version
    ConfigFile     []string      // Configuration file paths
    AutoLoadConfig bool          // Load ConfigFile in NewCliWithConfig (panics on error)
    RuntimePath    string        // Runtime directory for PID/log files (default "runtime/")
    StopTimeout    time.Duration // How long the stop command waits (default 30s)
}
```

#### `CliRunLoop` struct
Configuration for background service loops:
```go
type CliRunLoop struct {
    OnLoop     func()        // Function called in each loop iteration
    OnShutdown func()        // Function called on graceful shutdown
    TimeLoop   time.Duration // Interval between loop iterations (minimum 2s)
}
```

### Main Functions

- `NewCli() *Cli` - Create a new CLI instance with default settings
- `NewCliWithConfig(options CliOptions) *Cli` - Create CLI with custom configuration
- `AddCommand(command string, handler CliHandler)` - Add a command
- `AddCommandAndAlias(command, alias string, handler CliHandler)` - Add command with alias
- `StartService(command, startCmd string, handler CliHandler)` - Add a service command and the command that starts it as a daemon
- `StopService(stopCmd string)` - Add the command that stops the daemon
- `Run() error` - Run the command; returns `*CommandNotFoundError` (`errors.Is(err, gocli.ErrCommandNotFound)`) for an unknown command, and the start/stop errors
- `RunLoop(handler CliRunLoop)` - Run a loop until SIGINT/SIGTERM or `Shutdown()`
- `Shutdown()` / `IsShuttingDown() bool` - Stop the running loop / check whether it is stopping
- `LoadConfig()` - Load configuration from files (panics on error); `TryLoadConfig() error` returns the error
- `ReloadConfig() error` - Re-read the configuration into the same `Config` (used on SIGHUP)
- `Close() error` - Release the config file watcher
- `RuntimePath() string` - Runtime directory
- `Log(message ...interface{})` - Log messages with timestamp

Built-in command: `version` / `v` prints the application name and version. There is no automatic `help` command.

## Example Commands

The library includes example commands in the `example/commands/` directory:

- **random_string**: Generate random strings
- **world**: Display greeting message  
- **clear_log**: Clear application logs
- **listen**: Background service example

## Configuration

The library supports configuration files through the `go-config` dependency. You can specify configuration files when creating the CLI instance:

```go
cli := gocli.NewCliWithConfig(gocli.CliOptions{
    ConfigFile: []string{"config/app.conf", "config/database.conf"},
})
cli.LoadConfig() // or TryLoadConfig() to get the error instead of a panic
```

Load the configuration **before** other goroutines read `c.Config` (before `RunLoop`, which otherwise loads it itself). The first load fills `c.Config` without holding its lock (go-config v0.0.5), so it must not run concurrently with reads. Later loads (`LoadConfig`/`TryLoadConfig` again, `ReloadConfig`, SIGHUP) validate the files first and replace the values under the lock, so they are safe while `c.Config` is being read. `ReloadConfig` refuses to do a first load while `RunLoop` is running (`gocli.ErrConfigNotLoaded`). Call `cli.Close()` to release the config file watcher.

## Testing

Run the test suite:

```bash
# Run all tests (with the race detector)
go test -race ./...

# Run tests with verbose output
go test -v ./...

# Run specific test
go test -run TestNewCli
```

## Contributing

1. Fork the repository
2. Create your feature branch (`git checkout -b feature/amazing-feature`)
3. Commit your changes (`git commit -m 'Add some amazing feature'`)
4. Push to the branch (`git push origin feature/amazing-feature`)
5. Open a Pull Request

## Changelog

See [CHANGELOG.md](CHANGELOG.md).

## License

This project is licensed under the MIT License.

## Links

- [GitHub Repository](https://github.com/Volta-Global/go-cli)
- [Go Package Documentation](https://pkg.go.dev/github.com/Volta-Global/go-cli)
- [Examples](https://github.com/Volta-Global/go-cli/tree/main/example)