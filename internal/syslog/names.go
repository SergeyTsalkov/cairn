package syslog

import (
	"strconv"
	"strings"
)

// SeverityNames are the RFC 5424 severity keywords, by number.
var SeverityNames = []string{"emerg", "alert", "crit", "err", "warning", "notice", "info", "debug"}

// FacilityNames are the usual facility keywords, by number.
var FacilityNames = []string{"kern", "user", "mail", "daemon", "auth", "syslog", "lpr", "news",
	"uucp", "cron", "authpriv", "ftp", "ntp", "security", "console", "solaris-cron",
	"local0", "local1", "local2", "local3", "local4", "local5", "local6", "local7"}

var severityAliases = map[string]int{
	"emergency": 0, "panic": 0, "critical": 2, "error": 3, "warn": 4, "informational": 6,
}

// ParseSeverity reads a severity name ("err", "error", "warning", ...) or number.
func ParseSeverity(s string) (int, bool) {
	s = strings.ToLower(s)
	for i, n := range SeverityNames {
		if s == n {
			return i, true
		}
	}
	if n, ok := severityAliases[s]; ok {
		return n, true
	}
	if n, err := strconv.Atoi(s); err == nil && n >= 0 && n < len(SeverityNames) {
		return n, true
	}
	return 0, false
}

// ParseFacility reads a facility name ("auth", "local0", ...) or number.
func ParseFacility(s string) (int, bool) {
	s = strings.ToLower(s)
	for i, n := range FacilityNames {
		if s == n {
			return i, true
		}
	}
	if n, err := strconv.Atoi(s); err == nil && n >= 0 && n < len(FacilityNames) {
		return n, true
	}
	return 0, false
}
