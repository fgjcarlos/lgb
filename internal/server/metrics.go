package server

import (
	"crypto/subtle"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/fgjcarlos/lgb/internal/plc"
)

const metricsContentType = "text/plain; version=0.0.4; charset=utf-8"

// handleMetrics serves the state of the gateway in the Prometheus text format.
//
// Session tokens expire, so a scraper authenticates with server.metricsToken.
// When users exist and no token is set the endpoint is closed: the metrics name
// every PLC.
func (s *Server) handleMetrics(w http.ResponseWriter, r *http.Request) {
	if want := s.cfg.Server.MetricsToken; want != "" || s.authTokens != nil {
		got, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		if want == "" || !ok || subtle.ConstantTimeCompare([]byte(got), []byte(want)) != 1 {
			w.Header().Set("WWW-Authenticate", "Bearer")
			writeAPIError(w, http.StatusUnauthorized, "unauthorized", "metrics need the bearer token set in server.metricsToken")
			return
		}
	}
	w.Header().Set("Content-Type", metricsContentType)
	_, _ = w.Write([]byte(s.metricsText()))
}

// plcMetrics are the per-PLC samples. Counters restart when the PLC is edited,
// which Prometheus handles like a process restart.
var plcMetrics = []struct {
	name, kind, help string
	value            func(plc.Status) float64
}{
	{"lgb_plc_connected", "gauge", "Whether the PLC is connected.", func(s plc.Status) float64 { return boolValue(s.State == plc.StateConnected) }},
	{"lgb_plc_scans_total", "counter", "Completed scans.", func(s plc.Status) float64 { return float64(s.ScanCount) }},
	{"lgb_plc_reads_total", "counter", "Tag reads, including failed ones.", func(s plc.Status) float64 { return float64(s.ReadCount) }},
	{"lgb_plc_read_errors_total", "counter", "Failed tag reads.", func(s plc.Status) float64 { return float64(s.ReadErrorCount) }},
	{"lgb_plc_writes_total", "counter", "Tag writes, including failed ones.", func(s plc.Status) float64 { return float64(s.WriteCount) }},
	{"lgb_plc_write_errors_total", "counter", "Failed tag writes.", func(s plc.Status) float64 { return float64(s.WriteErrorCount) }},
	{"lgb_plc_connect_errors_total", "counter", "Failed connection attempts.", func(s plc.Status) float64 { return float64(s.ConnectErrorCount) }},
	{"lgb_plc_last_scan_timestamp_seconds", "gauge", "When the last scan completed, 0 if never.", func(s plc.Status) float64 { return unixSeconds(s.LastScan) }},
	{"lgb_plc_last_scan_duration_seconds", "gauge", "Duration of the last scan.", func(s plc.Status) float64 { return s.LastScanDuration.Seconds() }},
}

func (s *Server) metricsText() string {
	var b strings.Builder
	header := func(name, kind, help string) {
		fmt.Fprintf(&b, "# HELP %s %s\n# TYPE %s %s\n", name, help, name, kind)
	}
	header("lgb_start_time_seconds", "gauge", "When the gateway started.")
	fmt.Fprintf(&b, "lgb_start_time_seconds %v\n", unixSeconds(s.startedAt))
	if node, ok := s.spNode.(interface{ Connected() bool }); ok {
		header("lgb_mqtt_connected", "gauge", "Whether the MQTT broker is connected.")
		fmt.Fprintf(&b, "lgb_mqtt_connected %v\n", boolValue(node.Connected()))
	}
	if node, ok := s.spNode.(interface{ QueueStats() (int, uint64, bool) }); ok {
		if size, discarded, ok := node.QueueStats(); ok {
			header("lgb_mqtt_queue_size", "gauge", "Tag changes waiting in the store-and-forward queue.")
			fmt.Fprintf(&b, "lgb_mqtt_queue_size %d\n", size)
			header("lgb_mqtt_queue_discarded_total", "counter", "Queued tag changes discarded: queue full, tag or PLC removed, or not stored.")
			fmt.Fprintf(&b, "lgb_mqtt_queue_discarded_total %d\n", discarded)
		}
	}
	provider, ok := s.plcMgr.(plcDiagnosticsProvider)
	if !ok {
		return b.String()
	}
	statuses := provider.Statuses()
	for _, m := range plcMetrics {
		header(m.name, m.kind, m.help)
		for _, st := range statuses {
			fmt.Fprintf(&b, "%s{plc=\"%s\"} %v\n", m.name, labelEscaper.Replace(st.Name), m.value(st))
		}
	}
	return b.String()
}

// labelEscaper escapes a label value as the text format requires.
var labelEscaper = strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`)

func boolValue(b bool) float64 {
	if b {
		return 1
	}
	return 0
}

func unixSeconds(t time.Time) float64 {
	if t.IsZero() {
		return 0
	}
	return float64(t.UnixMilli()) / 1000
}
