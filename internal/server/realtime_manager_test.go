package server

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"

	"github.com/fgjcarlos/lgb/internal/config"
	"github.com/fgjcarlos/lgb/internal/plc"
)

// constantDriver answers 1.5 for every Float tag, except "NaN".
type constantDriver struct{}

func (constantDriver) Connect(context.Context) error { return nil }
func (constantDriver) Close() error                  { return nil }
func (constantDriver) Connected() bool               { return true }
func (constantDriver) WriteTag(string, any) error    { return nil }
func (constantDriver) ReadTag(tag string, dest any) error {
	*dest.(*float32) = 1.5
	if tag == "NaN" {
		*dest.(*float32) = float32(math.NaN())
	}
	return nil
}
func (d constantDriver) ReadMulti(tags []string, dests []any) ([]error, error) {
	errs := make([]error, len(tags))
	for i, tag := range tags {
		errs[i] = d.ReadTag(tag, dests[i])
	}
	return errs, nil
}

// TestTagsWebSocket_RealManager: every tag scanned by the real PLC manager
// reaches a realtime client, also when they are many and one is not a number.
func TestTagsWebSocket_RealManager(t *testing.T) {
	const tagCount = 200
	line := config.PLC{Name: "line1", ScanRate: "20ms", Tags: []config.TagDef{{Name: "NaN", Type: "Float"}}}
	for i := 1; i < tagCount; i++ {
		line.Tags = append(line.Tags, config.TagDef{Name: fmt.Sprint("T", i), Type: "Float"})
	}
	mgr := plc.NewManager(&config.Config{PLCs: []config.PLC{line}}, nil,
		func(config.PLC) plc.Driver { return constantDriver{} }, nil)
	_, baseURL, stop := startAPITestServer(t, mgr)
	defer stop()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	conn, _, err := websocket.Dial(ctx, "ws"+baseURL[len("http"):]+"/api/ws/tags", nil)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer func() { _ = conn.CloseNow() }()
	got := map[string]any{}
	for len(got) < tagCount {
		var msg struct {
			Type, Tag string
			Value     any
		}
		if err := wsjson.Read(ctx, conn, &msg); err != nil {
			t.Fatalf("received %d of %d tags: %v", len(got), tagCount, err)
		}
		if msg.Type == "tag_update" {
			got[msg.Tag] = msg.Value
		}
	}
	if got["NaN"] != nil || got["T1"] != 1.5 {
		t.Errorf("NaN = %v, T1 = %v; want null and 1.5", got["NaN"], got["T1"])
	}

	resp, err := http.Get(baseURL + "/api/tags/current")
	if err != nil {
		t.Fatalf("GET tags: %v", err)
	}
	defer resp.Body.Close()
	var body struct {
		Data []struct {
			Tag   string
			Value any
		}
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatalf("current tags are not valid JSON: %v", err)
	}
	if len(body.Data) == 0 || body.Data[0].Tag != "NaN" || body.Data[0].Value != nil {
		t.Errorf("current tags = %+v; want NaN first, as null", body.Data)
	}
}
