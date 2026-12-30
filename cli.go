package gocli

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	goargs "github.com/Volta-Global/go-args"
	goconfig "github.com/Volta-Global/go-config"
)

type CliHandler = func(c *Cli)

type Cli struct {
	// IsShutdown is true once RunLoop has stopped its loop and is about to call
	// OnShutdown.
	//
	// Deprecated: RunLoop only reads and writes this field from its own goroutine
	// (the one that calls OnLoop and OnShutdown), so it is only safe to use from
	// inside OnLoop/OnShutdown or after RunLoop returns. Setting it to true from
	// inside OnLoop still stops the loop. Use IsShuttingDown and Shutdown, which
	// are safe from any goroutine.
	IsShutdown bool

	Args   *goargs.Args
	Config *goconfig.Config

	handler     map[string]CliHandler
	runtimePath string
	configFile  []string
	appName     string
	version     string
	pidFile     string        // file holding the daemon PID (locked by the daemon while it runs)
	logFile     string        // file receiving the daemon stdout/stderr
	stopTimeout time.Duration // how long the stop command waits for the daemon to exit

	shutdown  atomic.Bool // set by Shutdown / a termination signal
	runMu     sync.Mutex  // guards cancelRun
	cancelRun func()      // cancels the RunLoop in progress, nil when none
	configMu  sync.Mutex  // serialises LoadConfig/ReloadConfig
	loaded    atomic.Bool // true once c.Config has been opened by the Cli
	cmdErr    error       // error reported by a built-in command (start/stop), returned by Run
	daemon    bool        // true inside a process started by the start command
	logOut    io.Writer   // destination of Log, os.Stdout when nil
}

type CliRunLoop struct {
	OnLoop     func()
	OnShutdown func()
	// TimeLoop is the interval between two OnLoop calls. Values below
	// MinTimeLoop (2 seconds) are raised to MinTimeLoop.
	TimeLoop time.Duration
}

const (
	YYYYMMDDHHMMSS string = "2006-01-02 15:04:05"

	// DefaultStopTimeout is how long the stop command waits for the daemon to
	// exit when CliOptions.StopTimeout is not set.
	DefaultStopTimeout = 30 * time.Second
)

// ErrCommandNotFound is wrapped by the error Run returns when the requested
// command is not registered.
var ErrCommandNotFound = errors.New("command not found")

// CommandNotFoundError is returned by Run when the requested command is not
// registered. errors.Is(err, ErrCommandNotFound) reports true for it.
type CommandNotFoundError struct {
	Command string
}

func (e *CommandNotFoundError) Error() string {
	return fmt.Sprintf("Command '%s' not found", e.Command)
}

func (e *CommandNotFoundError) Unwrap() error { return ErrCommandNotFound }

// NewCli creates a new instance of Cli with default options.
func NewCli() *Cli {
	c := NewCliWithConfig(CliOptions{})

	return c
}

// NewCliWithConfig creates a new instance of Cli with the provided options.
//
// Parameters:
// - config: CliOptions struct containing configuration options for the CLI.
func NewCliWithConfig(config CliOptions) *Cli {
	c := &Cli{}

	c.appName = config.AppName
	c.version = config.Version

	c.Config = &goconfig.Config{}
	c.configFile = config.ConfigFile

	if config.AutoLoadConfig {
		c.LoadConfig()
	}

	c.Args = &goargs.Args{}
	c.Args.Parse()

	if config.RuntimePath == "" {
		config.RuntimePath = "runtime/"
	}
	c.runtimePath = config.RuntimePath

	// The daemon files are named after the binary as it was invoked.
	binaryName := filepath.Base(os.Args[0])
	c.pidFile = filepath.Join(config.RuntimePath, binaryName+".pid")
	c.logFile = filepath.Join(config.RuntimePath, binaryName+".log")

	c.stopTimeout = config.StopTimeout
	if c.stopTimeout <= 0 {
		c.stopTimeout = DefaultStopTimeout
	}

	c.handler = map[string]CliHandler{}
	c.addDefaultCommand()

	return c
}

// LoadConfig loads the configuration files specified in the Cli instance.
// It panics when a file cannot be read; use TryLoadConfig to get the error.
func (c *Cli) LoadConfig() {
	if e := c.TryLoadConfig(); e != nil {
		panic(e)
	}
}

// ErrConfigNotLoaded is wrapped by the error ReloadConfig returns when it is
// called during RunLoop for a configuration that was never loaded.
var ErrConfigNotLoaded = errors.New("configuration was never loaded")

// TryLoadConfig loads the configuration files specified in the Cli instance and
// returns the error instead of panicking. It does nothing when no config file
// was configured.
//
// The first load fills c.Config in place without holding its lock (go-config
// v0.0.5), so it must happen before other goroutines read c.Config: call it
// before RunLoop (RunLoop also does it when nobody did) or before starting
// such goroutines. Later calls re-read the files like ReloadConfig, which is
// safe while c.Config is being read.
func (c *Cli) TryLoadConfig() error {
	if len(c.configFile) == 0 {
		return nil
	}

	c.configMu.Lock()
	defer c.configMu.Unlock()

	return c.loadLocked()
}

// ReloadConfig re-reads the configuration files into c.Config. The files are
// validated first, so a file that fails to parse leaves the current values in
// place. c.Config keeps pointing to the same *goconfig.Config and the values
// are replaced under its lock, so callers can keep reading it while a reload
// happens. RunLoop calls this on SIGHUP.
//
// During RunLoop it refuses (ErrConfigNotLoaded) when the configuration was
// never loaded, because the first load is not safe against concurrent reads.
func (c *Cli) ReloadConfig() error {
	if len(c.configFile) == 0 {
		return errors.New("no config file configured")
	}

	c.configMu.Lock()
	defer c.configMu.Unlock()

	if !c.loaded.Load() && c.loopActive() {
		return fmt.Errorf("%w: load it before RunLoop starts (fix the config file and restart)", ErrConfigNotLoaded)
	}
	return c.loadLocked()
}

// loadLocked loads or reloads the configuration; c.configMu must be held.
func (c *Cli) loadLocked() error {
	// Validate with a throw-away instance first, so a broken file never
	// leaves c.Config half filled. Close releases the file watcher that Open
	// starts.
	tmp := &goconfig.Config{}
	e := tmp.Open(c.configFile...)
	_ = tmp.Close()
	if e != nil {
		return e
	}

	if c.loaded.Load() {
		// Reload replaces the values while holding the config lock.
		return c.Config.Reload()
	}

	// First load: Open writes without the config lock (go-config v0.0.5),
	// see TryLoadConfig.
	if e := c.Config.Open(c.configFile...); e != nil {
		return e
	}
	c.loaded.Store(true)
	return nil
}

// Close releases the resources held by c.Config (its file watcher).
func (c *Cli) Close() error {
	return c.Config.Close()
}

// RuntimePath returns the runtime path of the Cli instance.
func (c *Cli) RuntimePath() string { return c.runtimePath }

// addDefaultCommand adds the default commands to the CLI instance.
func (c *Cli) addDefaultCommand() {
	c.AddCommandAndAlias("version", "v", func(c *Cli) {
		fmt.Println(c.appName, "\nVersi", c.version)
	})
}

// AddCommandAndAlias adds a command and its alias to the CLI instance.
//
// Parameters:
// - command: The main command string.
// - alias: The alias for the command.
// - handler: The function to handle the command.
func (c *Cli) AddCommandAndAlias(command string, alias string, handler CliHandler) {
	c.handler[command] = handler
	c.handler[alias] = handler
}

// AddCommand adds a command to the CLI instance.
//
// Parameters:
// - command: The command string.
// - handler: The function to handle the command.
func (c *Cli) AddCommand(command string, handler CliHandler) {
	c.handler[command] = handler
}

var logMu sync.Mutex

// Log logs a message with a timestamp. Each call writes one complete line, so
// lines from concurrent callers do not interleave.
//
// Parameters:
// - a: The message to log.
func (c *Cli) Log(a ...interface{}) {
	line := "[" + time.Now().Format(YYYYMMDDHHMMSS) + "] " + fmt.Sprintln(a...)

	w := c.logOut
	if w == nil {
		w = os.Stdout
	}

	logMu.Lock()
	defer logMu.Unlock()
	_, _ = io.WriteString(w, line)
}

// Run executes the command specified in the CLI arguments.
//
// It returns a *CommandNotFoundError (errors.Is(err, ErrCommandNotFound)) when
// the command is not registered, and the error of the built-in start/stop
// commands when they fail.
func (c *Cli) Run() error {
	h, exists := c.handler[c.Args.Command]
	if !exists || h == nil {
		return &CommandNotFoundError{Command: c.Args.Command}
	}

	c.cmdErr = nil
	h(c)

	return c.cmdErr
}
