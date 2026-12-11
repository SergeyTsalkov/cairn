// cairn-webapp serves the web UI. It can be restarted independently of cairn-receiver.
package main

import (
	"context"
	"crypto/tls"
	"flag"
	"log"
	"net"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/gofiber/fiber/v3"

	"cairn/internal/alerts"
	"cairn/internal/backup"
	"cairn/internal/config"
	"cairn/internal/db"
	"cairn/internal/deletions"
	"cairn/internal/intakes"
	"cairn/internal/logbackup"
	"cairn/internal/migrations"
	"cairn/internal/netfilter"
	"cairn/internal/webapp"
)

func main() {
	configPath := flag.String("config", "config.toml", "path to config file")
	flag.Parse()

	cfg, err := config.Load(*configPath)
	if err != nil {
		log.Fatal(err)
	}
	w := cfg.Webapp
	portLo, portHi, _ := w.IntakePortRange() // checked by config.Load
	key, err := w.SessionKeyBytes()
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

	runner := alerts.NewRunner(pool)
	runner.PublicURL = w.PublicURL
	go runner.Run(ctx)

	// Deletes systems' logs on request, a batch at a time.
	go deletions.NewWorker(pool).Run(ctx)

	// Uploads accounts' logs to their own buckets, if they've set one up.
	go logbackup.NewWorker(pool).Run(ctx)

	if bk := cfg.Backup; bk.Enabled() {
		bucket, err := backup.NewS3(bk)
		if err != nil {
			log.Fatalf("backup: %v", err)
		}
		log.Printf("settings backups: every %s to bucket %s, under %s", bk.Every(), bk.Bucket, bk.Prefix)
		go backup.NewRunner(pool, bucket, bk.Prefix, bk.Every()).Run(ctx)
	} else {
		log.Printf("settings backups are off: set [backup] bucket in the config to turn them on")
	}

	app, err := webapp.New(pool, webapp.Options{
		Alerts:          runner,
		SessionKey:      key,
		SessionDuration: w.SessionDuration(),
		SecureCookies:   w.SecureCookies(),
		TrustedProxies:  w.TrustedProxies(),
		ReceiverHost:    w.ReceiverHost,
		IntakePortLo:    portLo,
		IntakePortHi:    portHi,
		RetentionMonths: cfg.Intakes.RetentionMonths,
		// Ends live views when a shutdown signal arrives, so shutdown isn't
		// held up by open streams.
		Context: ctx,
	})
	if err != nil {
		log.Fatal(err)
	}

	ln, err := net.Listen("tcp", w.Listen)
	if err != nil {
		log.Fatal(err)
	}
	// Filter by IP first, so refused peers never reach the TLS handshake.
	allow, err := w.ConnectionAllowlist()
	if err != nil {
		log.Fatal(err)
	}
	if allow != nil {
		ln = netfilter.Listener(ln, allow)
	}
	scheme := "http"
	if w.TLS() {
		cert, err := tls.LoadX509KeyPair(w.TLSCert, w.TLSKey)
		if err != nil {
			log.Fatalf("loading TLS certificate: %v", err)
		}
		ln = tls.NewListener(ln, &tls.Config{
			Certificates: []tls.Certificate{cert},
			MinVersion:   tls.VersionTLS12,
		})
		scheme = "https"
	}

	go func() {
		<-ctx.Done()
		log.Print("shutting down")
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = app.ShutdownWithContext(shutdownCtx)
	}()

	switch {
	case w.BehindCloudflare:
		log.Printf("Cloudflare mode: only Cloudflare IPs%s may connect; client IP from CF-Connecting-IP",
			map[bool]string{true: " and allowed_ips", false: ""}[len(w.AllowedIPs) > 0])
	case allow != nil:
		log.Printf("only allowed_ips (%d entries) may connect", allow.Len())
	}
	log.Printf("cairn-webapp listening on %s://%s", scheme, w.Listen)
	if err := app.Listener(ln, fiber.ListenConfig{DisableStartupMessage: true}); err != nil {
		log.Fatal(err)
	}
}
