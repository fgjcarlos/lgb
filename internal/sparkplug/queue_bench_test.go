package sparkplug_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/fgjcarlos/lgb/internal/retry"
	"github.com/fgjcarlos/lgb/internal/sparkplug"
)

// BenchmarkStoreForward stores b.N changes during an outage and drains them, the
// source of the figures in docs/sparkplug-outages.md:
//
//	go test ./internal/sparkplug -run '^$' -bench StoreForward -benchtime 100000x
func BenchmarkStoreForward(b *testing.B) {
	for _, tags := range []int{100, 1} {
		b.Run(fmt.Sprintf("tags=%d", tags), func(b *testing.B) { benchStoreForward(b, tags) })
	}
}

func benchStoreForward(b *testing.B, tags int) {
	var defs []sparkplug.TagDef
	names := make([]string, tags)
	for i := range names {
		names[i] = fmt.Sprintf("Line1.Motor%02d.Speed", i)
		defs = append(defs, sparkplug.TagDef{Name: names[i], SparkplugType: "Float"})
	}
	path := filepath.Join(b.TempDir(), "outbox.db")
	quiet := slog.New(slog.NewTextHandler(io.Discard, nil))
	// node starts a node on the queue file; the broker is down when held.
	node := func(held bool) (*sparkplug.EdgeNode, *queueClient, func()) {
		q, err := sparkplug.OpenQueue(path, b.N, quiet)
		if err != nil {
			b.Fatal(err)
		}
		c := &queueClient{}
		c.connectFails.Store(held)
		en := sparkplug.NewEdgeNode(sparkplug.EdgeNodeConfig{
			GroupID: "plant-a", NodeID: "lgb-1", Client: c, Queue: q, Log: quiet,
			Devices:      []sparkplug.DeviceConfig{{DeviceID: "plc-a", Tags: defs}},
			RetryOptions: &retry.Options{Initial: time.Millisecond, Max: 5 * time.Millisecond},
		})
		en.HandlePLCConnection("plc-a", true)
		if err := en.Start(context.Background()); err != nil {
			b.Fatal(err)
		}
		return en, c, func() {
			if err := errors.Join(en.Stop(), q.Close()); err != nil {
				b.Fatal(err)
			}
		}
	}

	en, _, stop := node(true)
	start := time.Now()
	for i := 0; i < b.N; i++ {
		en.HandleTagUpdate(sparkplug.TagUpdate{PLCName: "plc-a", Tag: names[i%tags], Value: float32(i), Timestamp: time.Now()})
		if i%2000 == 1999 { // within the channel
			for queued(en) <= i-2000 {
				time.Sleep(50 * time.Microsecond)
			}
		}
	}
	for queued(en) < b.N {
		time.Sleep(50 * time.Microsecond)
	}
	b.ReportMetric(time.Since(start).Seconds(), "insert-s")
	stop()
	info, err := os.Stat(path)
	if err != nil {
		b.Fatal(err)
	}
	b.ReportMetric(float64(info.Size())/float64(b.N), "disk-B/change")

	start = time.Now()
	en, c, stop := node(false)
	for queued(en) > 0 {
		time.Sleep(50 * time.Microsecond)
	}
	b.ReportMetric(time.Since(start).Seconds(), "drain-s")
	c.mu.Lock()
	b.ReportMetric(float64(len(c.published)), "messages")
	c.mu.Unlock()
	stop()
}
