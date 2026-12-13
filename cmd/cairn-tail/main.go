// cairn-tail follows log files and sends their new lines to a syslog server,
// such as a Cairn intake. It runs on the machines whose files it reads, with
// its own config file (see cairn-tail.example.toml).
package main

import (
	"context"
	"log"
	"os"
	"os/signal"
	"syscall"

	"cairn/internal/conffile"
	"cairn/internal/tail"
)

func main() {
	cfg, err := tail.Load(conffile.PathFromArgs(tail.DefaultConfig))
	if err != nil {
		log.Fatal(err)
	}
	t, err := tail.New(cfg)
	if err != nil {
		log.Fatal(err)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	t.Run(ctx)
}
