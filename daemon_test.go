package gocli

import (
	"os"
	"testing"
	"time"

	goargs "github.com/Volta-Global/go-args"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// parseArgs parses args the way the daemon process will.
func parseArgs(args []string) *goargs.Args {
	old := os.Args
	os.Args = append([]string{"app"}, args...)
	defer func() { os.Args = old }()
	a := &goargs.Args{}
	a.Parse()
	return a
}

func TestDaemonArgs(t *testing.T) {
	cases := []struct {
		name string
		raw  []string
		want []string
	}{
		// v1.1.0 sliced raw[1:] and panicked on an empty slice.
		{"no args", nil, []string{"run"}},
		{"start only", []string{"mulai"}, []string{"run"}},
		{"flags after start", []string{"mulai", "port=8080", "--host=0.0.0.0"}, []string{"port=8080", "--host=0.0.0.0", "run"}},
		// v1.1.0 dropped port=8080 and kept "mulai", so the child ran
		// "mulai" again: an endless chain of daemons.
		{"flag before start", []string{"port=8080", "mulai"}, []string{"port=8080", "run"}},
		{"start repeated", []string{"mulai", "mulai"}, []string{"run"}},
		{"other plain word", []string{"foo", "mulai"}, []string{"foo", "run"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := daemonArgs(tc.raw, "run", "mulai")
			assert.Equal(t, tc.want, got)

			// The child always sees the service command, never startCmd.
			parsed := parseArgs(got)
			assert.Equal(t, "run", parsed.Command)
			if contains(tc.raw, "port=8080") {
				assert.Equal(t, "8080", parsed.GetString("port"))
			}
		})
	}
}

func contains(s []string, v string) bool {
	for _, x := range s {
		if x == v {
			return true
		}
	}
	return false
}

func TestStartServiceRegistersCommands(t *testing.T) {
	c := NewCli()
	ran := false
	c.StartService("run", "start", func(*Cli) { ran = true })
	c.StopService("stop")

	for _, name := range []string{"run", "start", "stop"} {
		assert.Contains(t, c.handler, name)
	}

	// Without the daemon marker the service runs in the foreground.
	c.Args = &goargs.Args{Command: "run"}
	assert.NoError(t, c.Run())
	assert.True(t, ran)
}

func TestStartServiceRejectsSameCommand(t *testing.T) {
	c := NewCli()
	assert.Panics(t, func() { c.StartService("run", "run", func(*Cli) {}) })
}

// procStartTime used to compute ticks*time.Second first, which overflows
// int64 after ~2.92 years of uptime and moved the start before boot.
func TestProcStartTime(t *testing.T) {
	boot := time.Unix(1_000_000_000, 0)
	assert.Equal(t, boot.Add(time.Second), procStartTime(boot, 100))
	assert.Equal(t, boot.Add(10*time.Millisecond), procStartTime(boot, 1))

	ticks := uint64(10_000_000_000) // 10^8 s ≈ 3.17 years of uptime
	got := procStartTime(boot, ticks)
	assert.Equal(t, boot.Add(100_000_000*time.Second), got)
	assert.True(t, got.After(boot))
}

func TestParseProcStat(t *testing.T) {
	// Fields after comm: state ppid pgrp session tty tpgid flags minflt
	// cminflt majflt cmajflt utime stime cutime cstime priority nice
	// num_threads itrealvalue starttime ...
	tail := " S 1 4321 4321 0 -1 4194560 100 0 0 0 1 2 0 0 20 0 5 0 98765 1000 200"
	st, err := parseProcStat([]byte("4321 (gocli.test)" + tail))
	require.NoError(t, err)
	assert.Equal(t, procStat{state: "S", session: 4321, startTicks: 98765}, st)

	// comm may contain spaces and parentheses.
	st, err = parseProcStat([]byte("4321 (my (app) 1)" + tail))
	require.NoError(t, err)
	assert.Equal(t, 4321, st.session)
	assert.Equal(t, uint64(98765), st.startTicks)

	for _, bad := range []string{"", "4321 gocli S 1", "4321 (x) S 1 2 3", "4321 (x) S 1 2 abc 0 -1 0 0 0 0 0 0 0 0 0 0 0 0 0 98765", "4321 (x) S 1 2 3 0 -1 0 0 0 0 0 0 0 0 0 0 0 0 0 -5"} {
		_, err := parseProcStat([]byte(bad))
		assert.Error(t, err, "%q", bad)
	}
}
