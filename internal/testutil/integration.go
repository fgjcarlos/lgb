package testutil

import (
	"os"
	"testing"
)

// RequireServicesEnv makes integration tests fail, instead of skip, when a
// service they need is missing. `make test-integration` sets it, so CI cannot
// pass with tests that never ran.
const RequireServicesEnv = "LGB_TEST_REQUIRE_SERVICES"

// ServiceUnavailable ends a test whose external service is missing.
func ServiceUnavailable(t testing.TB, format string, args ...any) {
	t.Helper()
	if os.Getenv(RequireServicesEnv) != "" {
		t.Fatalf(format, args...)
	}
	t.Skipf(format, args...)
}

// MQTTBroker returns the URL of the broker for integration tests. It must accept
// anonymous clients.
func MQTTBroker() string {
	if url := os.Getenv("LGB_TEST_MQTT_BROKER"); url != "" {
		return url
	}
	return "tcp://127.0.0.1:1883"
}
