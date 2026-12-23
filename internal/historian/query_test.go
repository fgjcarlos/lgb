package historian_test

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/fgjcarlos/lgb/internal/historian"
)

func TestStore_QueryOptionalBounds(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	store, err := historian.Open(ctx, filepath.Join(t.TempDir(), "lgb.db"), historian.Options{})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	base := time.Date(2026, 5, 26, 10, 0, 0, 0, time.UTC)
	at := func(sec int) time.Time { return base.Add(time.Duration(sec) * time.Second) }
	var batch []historian.Sample
	for sec, plcs := range [][]string{{"a"}, {"b"}, {"a", "b"}, {"c"}, {"a"}} {
		for _, name := range plcs {
			batch = append(batch, historian.Sample{PLCName: name, Tag: "Temp", Timestamp: at(sec), Value: sec})
		}
	}
	batch = append(batch, historian.Sample{PLCName: "d", Tag: "Other", Timestamp: at(9), Value: 9})
	if err := store.InsertBatch(ctx, batch); err != nil {
		t.Fatalf("InsertBatch: %v", err)
	}

	for _, tc := range []struct {
		name  string
		query historian.Query
		want  []string
	}{
		{"all time", historian.Query{PLCName: "a"}, []string{"a0", "a2", "a4"}},
		{"only from", historian.Query{PLCName: "a", From: at(1)}, []string{"a2", "a4"}},
		{"only to", historian.Query{PLCName: "a", To: at(2)}, []string{"a0", "a2"}},
		{"newest without from", historian.Query{PLCName: "a", Limit: 2}, []string{"a2", "a4"}},
		{"newest up to to", historian.Query{PLCName: "a", To: at(3), Limit: 1}, []string{"a2"}},
		{"oldest with from", historian.Query{PLCName: "a", From: at(0), Limit: 2}, []string{"a0", "a2"}},
		{"every PLC", historian.Query{}, []string{"a0", "b1", "a2", "b2", "c3", "a4"}},
		{"every PLC, newest", historian.Query{Limit: 3}, []string{"b2", "c3", "a4"}},
		{"every PLC, oldest from", historian.Query{From: at(1), Limit: 3}, []string{"b1", "a2", "b2"}},
		{"bounds beyond int64 nanoseconds", historian.Query{
			PLCName: "a",
			From:    time.Date(1000, 1, 1, 0, 0, 0, 0, time.UTC),
			To:      time.Date(9999, 1, 1, 0, 0, 0, 0, time.UTC),
		}, []string{"a0", "a2", "a4"}},
	} {
		tc.query.Tag = "Temp"
		samples, err := store.Query(ctx, tc.query)
		if err != nil {
			t.Errorf("%s: %v", tc.name, err)
			continue
		}
		var got []string
		for _, s := range samples {
			got = append(got, fmt.Sprintf("%s%v", s.PLCName, s.Value))
		}
		if !slices.Equal(got, tc.want) {
			t.Errorf("%s: got %v; want %v", tc.name, got, tc.want)
		}
	}
}
