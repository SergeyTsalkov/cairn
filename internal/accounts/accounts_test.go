package accounts

import (
	"context"
	"errors"
	"testing"

	"github.com/logwatcher/logserver/internal/testdb"
)

func TestAccounts(t *testing.T) {
	ctx := context.Background()
	s := NewStore(testdb.New(t))

	a, err := s.CreateAccount(ctx, "  Example Corp ")
	if err != nil {
		t.Fatal(err)
	}
	if a.Name != "Example Corp" {
		t.Errorf("name not trimmed: %q", a.Name)
	}
	if _, err := s.CreateAccount(ctx, "example corp"); !errors.Is(err, ErrAccountExists) {
		t.Errorf("case-insensitive duplicate: got %v", err)
	}
	if _, err := s.CreateAccount(ctx, "   "); err == nil {
		t.Error("blank account name accepted")
	}

	// An account with a login can't be deleted without purge.
	if _, err := s.CreateLogin(ctx, "EXAMPLE CORP", "joe@example.com", "password1"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(ctx, `INSERT INTO systems (account_id, name) VALUES ($1, 'web1')`, a.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(ctx, `CREATE TABLE ev_test PARTITION OF syslog_events FOR VALUES FROM (MINVALUE) TO (MAXVALUE)`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(ctx, `
		INSERT INTO syslog_events (received_at, keep_months, account_id, intake_id, system_id, source_ip,
		                           raw_header, facility, severity, syslog_version, message)
		VALUES (now(), 1, $1, 0, 0, '10.0.0.1', 'r', 1, 1, 0, 'm')`, a.ID); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteAccount(ctx, "Example Corp", false); !errors.Is(err, ErrAccountInUse) {
		t.Errorf("delete in-use: got %v", err)
	}
	if err := s.DeleteAccount(ctx, "Example Corp", true); err != nil {
		t.Fatalf("purge: %v", err)
	}
	var n int
	s.db.QueryRow(ctx, `SELECT (SELECT count(*) FROM logins) + (SELECT count(*) FROM systems) + (SELECT count(*) FROM syslog_events)`).Scan(&n)
	if n != 0 {
		t.Errorf("purge left %d rows behind", n)
	}
	if err := s.DeleteAccount(ctx, "Example Corp", false); !errors.Is(err, ErrAccountNotFound) {
		t.Errorf("delete missing: got %v", err)
	}

	// An empty account deletes without purge.
	s.CreateAccount(ctx, "empty")
	if err := s.DeleteAccount(ctx, "empty", false); err != nil {
		t.Errorf("delete empty: %v", err)
	}
}

func TestLogins(t *testing.T) {
	ctx := context.Background()
	s := NewStore(testdb.New(t))
	s.CreateAccount(ctx, "Acme")
	s.CreateAccount(ctx, "Globex")

	joe, err := s.CreateLogin(ctx, "acme", "  Joe@Acme.com ", "correct horse")
	if err != nil {
		t.Fatal(err)
	}
	if joe.Email != "joe@acme.com" || joe.AccountName != "Acme" {
		t.Errorf("login: %+v", joe)
	}
	if _, err := s.CreateLogin(ctx, "acme", "nick@acme.com", "correct horse"); err != nil {
		t.Fatal(err)
	}
	// Emails are unique across all accounts.
	if _, err := s.CreateLogin(ctx, "globex", "JOE@acme.com", "something else"); !errors.Is(err, ErrLoginExists) {
		t.Errorf("duplicate email in other account: got %v", err)
	}
	if _, err := s.CreateLogin(ctx, "nope", "x@y.com", "password1"); !errors.Is(err, ErrAccountNotFound) {
		t.Errorf("unknown account: got %v", err)
	}
	if _, err := s.CreateLogin(ctx, "acme", "bob@acme.com", "short"); err == nil {
		t.Error("short password accepted")
	}
	if _, err := s.CreateLogin(ctx, "acme", "not-an-email", "password1"); err == nil {
		t.Error("invalid email accepted")
	}

	if l, _ := s.ListLogins(ctx, "ACME"); len(l) != 2 {
		t.Errorf("ListLogins(acme) = %d", len(l))
	}
	if l, _ := s.ListLogins(ctx, "globex"); len(l) != 0 {
		t.Errorf("ListLogins(globex) = %d", len(l))
	}
	if l, _ := s.ListLogins(ctx, ""); len(l) != 2 {
		t.Errorf("ListLogins(all) = %d", len(l))
	}

	got, err := s.Authenticate(ctx, "JOE@acme.com", "correct horse")
	if err != nil || got.ID != joe.ID || got.AccountName != "Acme" {
		t.Fatalf("valid login: %+v %v", got, err)
	}
	if _, err := s.Authenticate(ctx, "joe@acme.com", "wrong password"); !errors.Is(err, ErrBadCredentials) {
		t.Errorf("wrong password: got %v", err)
	}
	if _, err := s.Authenticate(ctx, "nobody@acme.com", "correct horse"); !errors.Is(err, ErrBadCredentials) {
		t.Errorf("unknown email: got %v", err)
	}

	if err := s.SetPassword(ctx, "joe@acme.com", "new password!"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Authenticate(ctx, "joe@acme.com", "correct horse"); !errors.Is(err, ErrBadCredentials) {
		t.Error("old password still works")
	}
	after, err := s.Authenticate(ctx, "joe@acme.com", "new password!")
	if err != nil {
		t.Fatal(err)
	}
	if !after.SessionsValidAfter.After(joe.SessionsValidAfter) {
		t.Error("password change did not bump sessions_valid_after")
	}
	if err := s.SetPassword(ctx, "nobody@acme.com", "whatever123"); !errors.Is(err, ErrLoginNotFound) {
		t.Errorf("SetPassword unknown: got %v", err)
	}

	if err := s.DeleteLogin(ctx, "joe@acme.com"); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteLogin(ctx, "joe@acme.com"); !errors.Is(err, ErrLoginNotFound) {
		t.Errorf("delete again: got %v", err)
	}
}

// Composite foreign keys must stop rows from linking across accounts.
func TestCrossAccountLinksRejected(t *testing.T) {
	ctx := context.Background()
	s := NewStore(testdb.New(t))
	a, _ := s.CreateAccount(ctx, "A")
	b, _ := s.CreateAccount(ctx, "B")
	var groupA, systemB int64
	s.db.QueryRow(ctx, `INSERT INTO groups (account_id, name) VALUES ($1, 'g') RETURNING id`, a.ID).Scan(&groupA)
	s.db.QueryRow(ctx, `INSERT INTO systems (account_id, name) VALUES ($1, 's') RETURNING id`, b.ID).Scan(&systemB)

	for _, q := range []struct {
		name string
		sql  string
		args []any
	}{
		{"group_system (as A)", `INSERT INTO group_system (account_id, group_id, system_id) VALUES ($1, $2, $3)`, []any{a.ID, groupA, systemB}},
		{"group_system (as B)", `INSERT INTO group_system (account_id, group_id, system_id) VALUES ($1, $2, $3)`, []any{b.ID, groupA, systemB}},
		{"intake default group", `INSERT INTO intakes (account_id, group_id, name, protocol, port) VALUES ($1, $2, 'i', 'udp', 5514)`, []any{b.ID, groupA}},
	} {
		if _, err := s.db.Exec(ctx, q.sql, q.args...); err == nil {
			t.Errorf("%s: cross-account link was accepted", q.name)
		}
	}
}
