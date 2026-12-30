package gocli

import (
	"os"
	"testing"

	goargs "github.com/Volta-Global/go-args"
	"github.com/stretchr/testify/assert"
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
