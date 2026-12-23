package config

import (
	"fmt"
	"slices"

	"github.com/go-viper/mapstructure/v2"
	"github.com/knadh/koanf/parsers/yaml"
	"github.com/knadh/koanf/providers/file"
	"github.com/knadh/koanf/v2"
)

// UnknownKeys returns the settings in the YAML file at path that Config does
// not have, sorted, such as "historian.enabled" or "plcs[0].scanrate". Load
// ignores them, so a misspelled setting would otherwise go unnoticed. Letter
// case counts: a key that differs only in case can lose to its default.
func UnknownKeys(path string) ([]string, error) {
	k := koanf.New(".")
	if err := k.Load(file.Provider(path), yaml.Parser()); err != nil {
		return nil, fmt.Errorf("config: parsing %q: %w", path, err)
	}
	var meta mapstructure.Metadata
	dec, err := mapstructure.NewDecoder(&mapstructure.DecoderConfig{
		TagName:          "koanf",
		WeaklyTypedInput: true,
		Metadata:         &meta,
		MatchName:        func(key, field string) bool { return key == field },
		Result:           &Config{},
	})
	if err != nil {
		return nil, fmt.Errorf("config: unknown keys: %w", err)
	}
	if err := dec.Decode(k.Raw()); err != nil {
		return nil, fmt.Errorf("config: unknown keys: %w", err)
	}
	slices.Sort(meta.Unused)
	return meta.Unused, nil
}
