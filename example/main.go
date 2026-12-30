package main

import (
	"fmt"
	"os"

	gocli "github.com/Volta-Global/go-cli"
	"github.com/Volta-Global/go-cli/example/commands"
)

func main() {
	cli := gocli.NewCliWithConfig(gocli.CliOptions{
		AppName:     "Go CLI Demo",
		Version:     "1.0.0",
		ConfigFile:  []string{"config/main.conf"},
		RuntimePath: "runtime/",
	})

	cli.AddCommand("random_string", commands.RandomString)
	cli.AddCommand("world", commands.World)
	cli.AddCommand("clean_log", commands.Clearlog)
	cli.StartService("run", "mulai", commands.Listen)
	cli.StopService("berhenti")

	// Run returns an error for an unknown command and when start/stop fail;
	// exit non-zero so scripts and cron notice.
	if err := cli.Run(); err != nil {
		fmt.Println(err.Error())
		os.Exit(1)
	}
}
