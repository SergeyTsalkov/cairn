// cairn-receiver listens on every intake's port and stores incoming syslog
// messages. It runs independently of cairn-webapp.
//
// Intakes are read at startup; restart the receiver after adding or changing
// one. Ports below 1024 (like 514) need root or CAP_NET_BIND_SERVICE.
package main

import (
	"context"
	"flag"
	"log"
	"os"
	"os/signal"
	"syscall"

	"cairn/internal/config"
	"cairn/internal/db"
	"cairn/internal/intakes"
	"cairn/internal/migrations"
	"cairn/internal/receiver"
)

func main() {
	configPath := flag.String("config", "config.toml", "path to config file")
	flag.Parse()

	cfg, err := config.Load(*configPath)
	if err != nil {
		log.Fatal(err)
	}
	loc, err := cfg.Receiver.Location()
	if err != nil {
		log.Fatal(err)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	pool, err := db.Open(ctx, cfg.Database.DSN())
	if err != nil {
		log.Fatal(err)
	}
	defer pool.Close()

	sqlDB := db.SQL(pool)
	pending, err := migrations.Pending(ctx, sqlDB)
	sqlDB.Close()
	if err != nil {
		log.Fatalf("checking migrations: %v", err)
	}
	if pending > 0 {
		log.Fatalf("database has %d pending migration(s); run `cairnctl migrate up` first", pending)
	}

	if err := intakes.NewStore(pool).WarnRetention(ctx, cfg.Intakes.RetentionMonths, log.Printf); err != nil {
		log.Printf("checking intake retention: %v", err)
	}
	r := receiver.New(pool, receiver.Options{Bind: cfg.Receiver.Bind, Location: loc})
	if err := r.Start(ctx); err != nil {
		log.Fatal(err)
	}
	<-ctx.Done()
	log.Print("shutting down; storing buffered events")
	r.Wait()
	log.Print("stopped")
}
