package gocli

import "time"

type CliOptions struct {
	ConfigFile     []string
	RuntimePath    string
	AutoLoadConfig bool
	AppName        string
	Version        string
	// StopTimeout is how long the stop command waits for the daemon to exit
	// after sending SIGTERM. Zero means DefaultStopTimeout (30 seconds).
	StopTimeout time.Duration
}
