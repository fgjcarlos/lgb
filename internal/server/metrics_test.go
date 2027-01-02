package server

import (
	"crypto/rand"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/fgjcarlos/lgb/internal/auth"
	"github.com/fgjcarlos/lgb/internal/plc"
	"github.com/fgjcarlos/lgb/internal/testutil"
)

type metricsPLCManager struct {
	PLCManager
	statuses []plc.Status
}

func (m metricsPLCManager) Statuses() []plc.Status { return m.statuses }

type metricsNode struct{ SparkplugNode }

func (metricsNode) Connected() bool { return true }

func scrape(s *Server, authorization string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, "/metrics", nil)
	if authorization != "" {
		req.Header.Set("Authorization", authorization)
	}
	rec := httptest.NewRecorder()
	s.handleMetrics(rec, req)
	return rec
}

func TestMetrics_Content(t *testing.T) {
	s := New(testutil.MinimalConfig(t), testutil.NewLogger(t), nil, Opts{SpNode: metricsNode{}, PLCMgr: metricsPLCManager{statuses: []plc.Status{
		{Name: `li"ne\1`, State: plc.StateConnected, ReadCount: 2500000, ReadErrorCount: 3, LastScan: time.UnixMilli(1700000000500), LastScanDuration: 20 * time.Millisecond},
		{Name: "line2", State: plc.StateDisconnected},
	}}})
	body := scrape(s, "").Body.String()
	for _, want := range []string{
		"# TYPE lgb_plc_reads_total counter\n",
		"lgb_mqtt_connected 1\n",
		`lgb_plc_connected{plc="li\"ne\\1"} 1` + "\n",
		`lgb_plc_connected{plc="line2"} 0` + "\n",
		`lgb_plc_reads_total{plc="li\"ne\\1"} 2.5e+06` + "\n",
		`lgb_plc_read_errors_total{plc="li\"ne\\1"} 3` + "\n",
		`lgb_plc_last_scan_timestamp_seconds{plc="li\"ne\\1"} 1.7000000005e+09` + "\n",
		`lgb_plc_last_scan_timestamp_seconds{plc="line2"} 0` + "\n",
		`lgb_plc_last_scan_duration_seconds{plc="li\"ne\\1"} 0.02` + "\n",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("metrics lack %q:\n%s", want, body)
		}
	}
}

func TestMetrics_Access(t *testing.T) {
	token := rand.Text()
	for _, tc := range []struct {
		name, token, header string
		users               bool
		want                int
	}{
		{"no users", "", "", false, http.StatusOK},
		{"users, no token configured", "", "Bearer ", true, http.StatusUnauthorized},
		{"no header", token, "", true, http.StatusUnauthorized},
		{"wrong token", token, "Bearer " + token + "x", true, http.StatusUnauthorized},
		{"right token", token, "Bearer " + token, true, http.StatusOK},
		{"token without users", token, "", false, http.StatusUnauthorized},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := testutil.MinimalConfig(t)
			cfg.Server.MetricsToken = tc.token
			var opts Opts
			if tc.users {
				opts.AuthTokens = auth.NewTokenService(rand.Text(), time.Hour)
			}
			if got := scrape(New(cfg, testutil.NewLogger(t), nil, opts), tc.header).Code; got != tc.want {
				t.Errorf("status = %d; want %d", got, tc.want)
			}
		})
	}
}

type queueNode struct{ SparkplugNode }

func (queueNode) QueueStats() (int, uint64, bool) { return 7, 3, true }

type noQueueNode struct{ SparkplugNode }

func (noQueueNode) QueueStats() (int, uint64, bool) { return 0, 0, false }

func TestMetrics_MQTTQueue(t *testing.T) {
	cfg := testutil.MinimalConfig(t)
	body := scrape(New(cfg, testutil.NewLogger(t), nil, Opts{SpNode: queueNode{}}), "").Body.String()
	for _, want := range []string{
		"# TYPE lgb_mqtt_queue_size gauge\n", "lgb_mqtt_queue_size 7\n",
		"# TYPE lgb_mqtt_queue_discarded_total counter\n", "lgb_mqtt_queue_discarded_total 3\n",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("metrics lack %q:\n%s", want, body)
		}
	}
	body = scrape(New(cfg, testutil.NewLogger(t), nil, Opts{SpNode: noQueueNode{}}), "").Body.String()
	if strings.Contains(body, "lgb_mqtt_queue") {
		t.Errorf("queue metrics without a queue:\n%s", body)
	}
}
