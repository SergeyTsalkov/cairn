package intakes

import (
	"context"
	"errors"
	"testing"

	"github.com/logwatcher/logserver/internal/testdb"
)

func TestIntakes(t *testing.T) {
	ctx := context.Background()
	pool := testdb.New(t)
	s := NewStore(pool)
	pool.Exec(ctx, `INSERT INTO accounts (name) VALUES ('Acme'), ('Globex')`)

	i, err := s.Create(ctx, NewIntake{AccountName: "acme", Name: "Web", Listen: "UDP/5514",
		AutoAdd: true, KeepMonths: 3, GroupName: "web"})
	if err != nil {
		t.Fatal(err)
	}
	if i.Listen() != "udp/5514" || i.AccountName != "Acme" || i.GroupName != "web" || i.GroupID == nil {
		t.Errorf("created %+v", i)
	}
	// Same group name reuses the group.
	j, err := s.Create(ctx, NewIntake{AccountName: "acme", Name: "Web TCP", Listen: "tcp/5514",
		AutoAdd: true, KeepMonths: 3, GroupName: "web"})
	if err != nil || *j.GroupID != *i.GroupID {
		t.Errorf("group not reused: %v", err)
	}
	// Ports are global across accounts.
	if _, err := s.Create(ctx, NewIntake{AccountName: "globex", Name: "x", Listen: "udp/5514", KeepMonths: 1}); !errors.Is(err, ErrPortInUse) {
		t.Errorf("duplicate port: got %v", err)
	}
	if _, err := s.Create(ctx, NewIntake{AccountName: "nope", Name: "x", Listen: "udp/1", KeepMonths: 1}); !errors.Is(err, ErrNoAccount) {
		t.Errorf("unknown account: got %v", err)
	}
	for _, bad := range []NewIntake{
		{AccountName: "acme", Name: "x", Listen: "udp/0", KeepMonths: 1},
		{AccountName: "acme", Name: "x", Listen: "sctp/5", KeepMonths: 1},
		{AccountName: "acme", Name: "x", Listen: "udp/6000", KeepMonths: 0},
		{AccountName: "acme", Name: " ", Listen: "udp/6000", KeepMonths: 1},
	} {
		if _, err := s.Create(ctx, bad); err == nil {
			t.Errorf("accepted invalid intake %+v", bad)
		}
	}
	if l, _ := s.List(ctx, "globex"); len(l) != 0 {
		t.Errorf("globex has %d intakes", len(l))
	}
	if l, _ := s.List(ctx, ""); len(l) != 2 {
		t.Errorf("total %d intakes", len(l))
	}
	if err := s.Delete(ctx, "tcp/5514"); err != nil {
		t.Fatal(err)
	}
	if err := s.Delete(ctx, "tcp/5514"); !errors.Is(err, ErrNotFound) {
		t.Errorf("delete again: %v", err)
	}
}
