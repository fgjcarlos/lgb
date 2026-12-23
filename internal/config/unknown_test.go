package config

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestUnknownKeys(t *testing.T) {
	path := filepath.Join(t.TempDir(), "lgb.yaml")
	yaml := `
gateway: {logFormat: text, loglevel: debug}
historian: {enabled: true, retentionDays: 7}
backup:
  repos: [{url: /r, retention: {keepDaily: 1, keepLast: 5}}]
plcs:
  - {name: p, address: 1.2.3.4, tags: [{name: T, type: Float, writeable: true, deadband: {absolute: 1}}]}
extra: 1
`
	if err := os.WriteFile(path, []byte(yaml), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := UnknownKeys(path)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"backup.repos[0].retention.keepLast", "extra", "gateway.loglevel", "historian.enabled", "plcs[0].tags[0].writeable"}
	if !slices.Equal(got, want) {
		t.Errorf("UnknownKeys = %v; want %v", got, want)
	}
}

// TestShippedConfigsHaveNoUnknownKeys keeps the YAML files of the repository
// in step with the schema.
func TestShippedConfigsHaveNoUnknownKeys(t *testing.T) {
	for _, path := range []string{"../../docker/lgb.dev.yaml", "../../docker/production/lgb.yaml"} {
		got, err := UnknownKeys(path)
		if err != nil {
			t.Fatal(err)
		}
		if len(got) != 0 {
			t.Errorf("%s: unknown keys %v", path, got)
		}
	}
}
