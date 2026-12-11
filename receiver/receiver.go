package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"strconv"
	"time"

	"gorm.io/datatypes"
	"gorm.io/gorm"
	syslog "gopkg.in/mcuadros/go-syslog.v2"
	"gopkg.in/mcuadros/go-syslog.v2/format"
)

func startReceiver(db *gorm.DB, intakes []Intake) {
	if len(intakes) == 0 {
		log.Fatal("no intakes configured — nothing to listen on")
	}

	for _, intake := range intakes {
		ch := make(syslog.LogPartsChannel, 1000)

		srv := syslog.NewServer()
		srv.SetFormat(syslog.Automatic)
		srv.SetHandler(syslog.NewChannelHandler(ch))

		addr := fmt.Sprintf("0.0.0.0:%d", intake.Port)
		switch intake.Protocol {
		case "udp":
			if err := srv.ListenUDP(addr); err != nil {
				log.Fatalf("intake %d: UDP listen on %s: %v", intake.ID, addr, err)
			}
		case "tcp":
			if err := srv.ListenTCP(addr); err != nil {
				log.Fatalf("intake %d: TCP listen on %s: %v", intake.ID, addr, err)
			}
		default:
			log.Fatalf("intake %d: unknown protocol %q", intake.ID, intake.Protocol)
		}

		if err := srv.Boot(); err != nil {
			log.Fatalf("intake %d: server boot: %v", intake.ID, err)
		}
		log.Printf("intake %d (%s): listening %s on %s (account=%d auto_add=%v)",
			intake.ID, intake.Name, intake.Protocol, addr, intake.AccountID, intake.AutoAdd)

		go func() { srv.Wait() }()
		go processEvents(db, ch, intake)
	}

	select {} // block forever
}

type systemCacheKey struct {
	accountID int64
	name      string
}

type ipCacheKey struct {
	systemID int64
	ip       string
}

func processEvents(db *gorm.DB, ch syslog.LogPartsChannel, intake Intake) {
	systemCache := map[systemCacheKey]int64{}
	ipCache := map[ipCacheKey]bool{}

	for parts := range ch {
		event := buildEvent(parts, intake.Protocol, intake.AccountID)

		if event.System == nil {
			if !intake.AutoAdd {
				continue
			}
		} else {
			systemID, err := ensureSystem(db, systemCache, intake, *event.System)
			if err != nil {
				log.Printf("ensure system error: %v", err)
				continue
			}
			if systemID == 0 {
				// auto_add=false and system not known
				continue
			}
			ensureSystemIP(db, ipCache, systemID, event.SourceIP)
		}

		if err := db.Create(event).Error; err != nil {
			log.Printf("insert error: %v", err)
		}
	}
}

// ensureSystem returns the system ID, or 0 if auto_add=false and the system doesn't exist.
func ensureSystem(db *gorm.DB, cache map[systemCacheKey]int64, intake Intake, name string) (int64, error) {
	key := systemCacheKey{intake.AccountID, name}
	if id, ok := cache[key]; ok {
		return id, nil
	}

	if !intake.AutoAdd {
		var sys System
		err := db.Where("account_id = ? AND name = ?", intake.AccountID, name).First(&sys).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return 0, nil
		}
		if err != nil {
			return 0, err
		}
		cache[key] = sys.ID
		return sys.ID, nil
	}

	// Insert if not exists; RETURNING id is non-empty only when the row is newly created.
	var newID int64
	db.Raw("INSERT INTO systems (account_id, name) VALUES (?, ?) ON CONFLICT DO NOTHING RETURNING id",
		intake.AccountID, name).Scan(&newID)

	var systemID int64
	if newID != 0 {
		systemID = newID
		if intake.GroupID != nil {
			db.Exec("INSERT INTO group_system (group_id, system_id) VALUES (?, ?) ON CONFLICT DO NOTHING",
				*intake.GroupID, systemID)
		}
	} else {
		var sys System
		if err := db.Where("account_id = ? AND name = ?", intake.AccountID, name).First(&sys).Error; err != nil {
			return 0, err
		}
		systemID = sys.ID
	}

	cache[key] = systemID
	return systemID, nil
}

func ensureSystemIP(db *gorm.DB, cache map[ipCacheKey]bool, systemID int64, ip string) {
	key := ipCacheKey{systemID, ip}
	if cache[key] {
		return
	}

	db.Exec("INSERT INTO system_ip (system_id, ip) VALUES (?, ?) ON CONFLICT DO NOTHING", systemID, ip)
	cache[key] = true
}

func buildEvent(parts format.LogParts, transport string, accountID int64) *SyslogEvent {
	event := &SyslogEvent{
		ReceivedAt: time.Now(),
		AccountID:  accountID,
		Transport:  transport,
	}

	// source IP and port from "client" field ("host:port")
	if client, ok := parts["client"].(string); ok {
		host, portStr, err := net.SplitHostPort(client)
		if err == nil {
			event.SourceIP = host
			if port, err := strconv.Atoi(portStr); err == nil {
				event.SourcePort = &port
			}
		} else {
			event.SourceIP = client
		}
	}
	if event.SourceIP == "" {
		event.SourceIP = "0.0.0.0"
	}

	// TLS connections upgrade the transport label
	if tls, ok := parts["tls_peer"].(string); ok && tls != "" {
		event.Transport = "tcp+tls"
	}

	// raw message: marshal all parts as JSON since the library doesn't expose raw bytes
	if b, err := json.Marshal(parts); err == nil {
		event.RawMessage = string(b)
	}

	// parsed syslog fields
	if v, ok := parts["priority"].(int); ok {
		event.Pri = &v
	}
	if v, ok := parts["facility"].(int); ok {
		event.Facility = &v
	}
	if v, ok := parts["severity"].(int); ok {
		event.Severity = &v
	}
	if v, ok := parts["version"].(int); ok {
		event.SyslogVersion = &v
	}
	if ts, ok := parts["timestamp"].(time.Time); ok && !ts.IsZero() {
		event.EventTime = &ts
	}
	if v, ok := stringField(parts, "hostname"); ok {
		event.Hostname = &v
		event.System = &v
	}
	if v, ok := stringField(parts, "tag"); ok {
		event.AppName = &v
	}
	if v, ok := stringField(parts, "app_name"); ok {
		event.AppName = &v
	}
	if v, ok := stringField(parts, "proc_id"); ok {
		event.ProcID = &v
	}
	if v, ok := stringField(parts, "msg_id"); ok {
		event.MsgID = &v
	}

	// structured_data is a raw RFC5424 string; store as a JSON string in jsonb
	if sd, ok := parts["structured_data"].(string); ok && sd != "" && sd != "-" {
		if b, err := json.Marshal(sd); err == nil {
			event.StructuredData = datatypes.JSON(b)
		}
	}

	// RFC5424 uses "message"; RFC3164 uses "content"
	if v, ok := stringField(parts, "message"); ok {
		event.Message = &v
	} else if v, ok := stringField(parts, "content"); ok {
		event.Message = &v
	}

	return event
}

// stringField returns a non-empty string value from LogParts.
func stringField(parts format.LogParts, key string) (string, bool) {
	v, ok := parts[key].(string)
	return v, ok && v != ""
}
