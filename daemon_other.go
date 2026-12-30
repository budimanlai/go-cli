//go:build !(darwin || linux || freebsd || netbsd || openbsd || dragonfly)

package gocli

// Daemon mode needs setsid and flock; on other platforms the start and stop
// commands report ErrDaemonUnsupported and the service command runs in the
// foreground.

func (c *Cli) startDaemon(command, startCmd string) error { return ErrDaemonUnsupported }

func (c *Cli) stopDaemon() error { return ErrDaemonUnsupported }

func (c *Cli) runDaemonChild(fdStr string, handler CliHandler) { handler(c) }
