package aclstore

import (
	"context"
	"testing"

	"github.com/fgjcarlos/lgb/internal/config"
)

func TestStale(t *testing.T) {
	plcs := []config.PLC{{Name: "p1", Tags: []config.TagDef{{Name: "t1"}}}, {Name: "p2"}}
	got := Stale([]ACLRule{
		{ID: 1, PLC: "p1", Tag: "t1"},
		{ID: 2, PLC: "p1", Tag: "removed"},
		{ID: 3, PLC: "gone", Tag: "t1"},
		{ID: 4, PLC: "p2", Tag: "t1"},
		{ID: 5, PLC: "p1", Tag: "T1"},
	}, plcs)
	if len(got) != 4 || got[0].ID != 2 || got[1].ID != 3 || got[2].ID != 4 || got[3].ID != 5 {
		t.Fatalf("stale = %+v, want ids 2..5", got)
	}
}

func TestDeleteRules(t *testing.T) {
	ctx := context.Background()
	s, err := Open(ctx, ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	for _, tag := range []string{"a", "b"} {
		if err := s.CreateRule(ctx, ACLRule{Role: "operator", PLC: "p", Tag: tag, AllowWrite: true}); err != nil {
			t.Fatal(err)
		}
	}
	rules, err := s.ListRules(ctx)
	if err != nil {
		t.Fatal(err)
	}

	// All or nothing: the second delete fails, so the first is rolled back.
	if _, err := s.db.Exec(`CREATE TRIGGER keep_b BEFORE DELETE ON tag_acl WHEN OLD.tag = 'b' BEGIN SELECT RAISE(ABORT, 'no'); END`); err != nil {
		t.Fatal(err)
	}
	if deleted, err := s.DeleteRules(ctx, rules); err == nil || deleted != nil {
		t.Fatalf("DeleteRules = %v, %v; want only an error", deleted, err)
	}
	if left, _ := s.ListRules(ctx); len(left) != 2 {
		t.Fatalf("rules left after a failed delete = %d, want 2", len(left))
	}
	if _, err := s.db.Exec(`DROP TRIGGER keep_b`); err != nil {
		t.Fatal(err)
	}

	// A rule pointed elsewhere after it was listed is not the one judged stale.
	if err := s.UpdateRule(ctx, rules[1].ID, ACLRule{Role: "operator", PLC: "p", Tag: "c", AllowWrite: true}); err != nil {
		t.Fatal(err)
	}
	deleted, err := s.DeleteRules(ctx, rules)
	if err != nil || len(deleted) != 1 || deleted[0].Tag != "a" {
		t.Fatalf("DeleteRules = %+v, %v; want only rule a", deleted, err)
	}
	if left, _ := s.ListRules(ctx); len(left) != 1 || left[0].Tag != "c" {
		t.Fatalf("rules left = %+v, want only c", left)
	}
}
