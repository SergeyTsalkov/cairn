package query

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/logwatcher/logserver/internal/syslog"
)

// Hosts finds the IDs of the systems whose names match a LIKE pattern
// (case-insensitively), within the account being searched.
type Hosts func(pattern string) ([]int64, error)

// SQL turns a query into a condition on syslog_events aliased "e". arg adds a
// parameter and returns its placeholder; hosts resolves host: terms.
//
// Text matches use ILIKE, which the trigram indexes on message and app_name
// serve. host: terms become system IDs before the query runs, rather than a
// subquery: knowing the system lets Postgres walk that system's index newest
// first and stop after a page, instead of reading all its events and sorting.
// Severity and facility are written as literals, so the planner can use the
// partial indexes on severity.
func SQL(n Node, arg func(any) string, hosts Hosts) (string, error) {
	switch n := n.(type) {
	case Term:
		return termSQL(n, arg, hosts)
	case Not:
		x, err := SQL(n.X, arg, hosts)
		if err != nil {
			return "", err
		}
		// A missing app_name makes ILIKE NULL; NOT NULL would drop the row.
		return "NOT coalesce(" + x + ", false)", nil
	case And:
		return join(n.Xs, " AND ", arg, hosts)
	case Or:
		return join(n.Xs, " OR ", arg, hosts)
	}
	return "", fmt.Errorf("query: unknown node %T", n)
}

func join(xs []Node, op string, arg func(any) string, hosts Hosts) (string, error) {
	parts := make([]string, len(xs))
	for i, x := range xs {
		s, err := SQL(x, arg, hosts)
		if err != nil {
			return "", err
		}
		parts[i] = s
	}
	return "(" + strings.Join(parts, op) + ")", nil
}

func termSQL(t Term, arg func(any) string, hosts Hosts) (string, error) {
	switch t.Field {
	case "":
		p := arg("%" + escapeLike(t.Value) + "%")
		return "(e.message ILIKE " + p + " OR e.app_name ILIKE " + p + ")", nil
	case "message":
		return "e.message ILIKE " + arg("%"+escapeLike(t.Value)+"%"), nil
	case "program":
		return "e.app_name ILIKE " + arg(wildcard(t.Value)), nil
	case "host":
		ids, err := hosts(wildcard(t.Value))
		if err != nil {
			return "", err
		}
		switch len(ids) {
		case 0:
			return "false", nil
		case 1:
			return "e.system_id = " + arg(ids[0]), nil
		}
		return "e.system_id = ANY(" + arg(ids) + ")", nil
	case "severity":
		n, ok := syslog.ParseSeverity(t.Value)
		if !ok {
			return "", &Error{0, fmt.Sprintf("%q isn't a severity. Use one of %s.", t.Value,
				strings.Join(syslog.SeverityNames, ", "))}
		}
		if n == 7 {
			return "true", nil // debug or more severe: everything
		}
		return "e.severity <= " + strconv.Itoa(n), nil
	case "facility":
		n, ok := syslog.ParseFacility(t.Value)
		if !ok {
			return "", &Error{0, fmt.Sprintf("%q isn't a facility, such as auth, daemon, kern or local0.", t.Value)}
		}
		return "e.facility = " + strconv.Itoa(n), nil
	}
	return "", fmt.Errorf("query: unknown field %q", t.Field)
}

// escapeLike makes s match literally in a LIKE pattern.
func escapeLike(s string) string {
	return strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(s)
}

// wildcard is a whole-value LIKE pattern where * matches anything.
func wildcard(s string) string {
	return strings.ReplaceAll(escapeLike(s), "*", "%")
}
