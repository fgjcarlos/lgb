// Package config — per-PLC validation extracted from Config.Validate.
// Requirements: PCS-STORE-1.7, PLC-CFG-1.1.
package config

import (
	"fmt"
	"math"
	"strings"
	"time"

	errs "github.com/fgjcarlos/lgb/internal/errors"
)

// ValidatePLC validates a single PLC entry against schema constraints.
// It returns a joined error (via errors.Join) so ALL violations are reported
// at once, with each constituent wrapping ErrConfigInvalid so errors.Is works.
// Returns nil when the entry is valid.
//
// Rules enforced:
//   - name must not be blank nor contain "/", "+" or "#" (#195)
//   - address must not be empty (PLC-CFG-1.2)
//   - socketTimeout must be a valid positive duration when non-empty (PLC-CFG-1.3/1.4)
//   - scanRate must be a valid positive duration when non-empty (PLC-CFG-1.5)
//   - slot must be in [0, 15] (PLC-CFG-1.6)
//   - each tag: name and type must be non-empty; type must be a Sparkplug scalar (SPK-CFG-2.6/2.7)
//   - tag names must not repeat (#195)
//   - tag deadband: finite and >= 0, percent <= 100, numeric types only (#60)
//   - tag Writable is accepted without validation (PCS-CFG-5.1 — stored, not enforced)
//   - PLC and tag retentionDays in [0, MaxRetentionDays]; 0 inherits (#85)
func ValidatePLC(p PLC) error {
	return errs.Join(append(validatePLCName(p.Name), plcSettingsViolations(p)...)...)
}

// ValidatePLCUpdate is ValidatePLC for a PLC stored as storedName. Keeping the
// name is allowed even if it is invalid: it may predate the name rule (#195).
func ValidatePLCUpdate(storedName string, p PLC) error {
	if p.Name == storedName {
		return errs.Join(plcSettingsViolations(p)...)
	}
	return ValidatePLC(p)
}

// validatePLCName checks the name, which is also the Sparkplug device ID: a
// topic level, where "+" and "#" are wildcards and "/" adds another level.
func validatePLCName(name string) []error {
	if strings.TrimSpace(name) == "" {
		return []error{errorf("name: must not be empty: %w", ErrConfigInvalid)}
	}
	if strings.ContainsAny(name, "/+#") {
		return []error{errorf("name: %q must not contain \"/\", \"+\" or \"#\": %w", name, ErrConfigInvalid)}
	}
	return nil
}

func plcSettingsViolations(p PLC) []error {
	var violations []error

	if p.Address == "" {
		violations = append(violations, errorf("address: must not be empty: %w", ErrConfigInvalid))
	}

	if p.SocketTimeout != "" {
		d, err := time.ParseDuration(p.SocketTimeout)
		if err != nil {
			violations = append(violations, errorf("socketTimeout: %q is not a valid Go duration: %w", p.SocketTimeout, ErrConfigInvalid))
		} else if d <= 0 {
			violations = append(violations, errorf("socketTimeout: must be positive, got %q: %w", p.SocketTimeout, ErrConfigInvalid))
		}
	}

	if p.ScanRate != "" {
		d, err := time.ParseDuration(p.ScanRate)
		if err != nil {
			violations = append(violations, errorf("scanRate: %q is not a valid Go duration: %w", p.ScanRate, ErrConfigInvalid))
		} else if d <= 0 {
			violations = append(violations, errorf("scanRate: must be positive, got %q: %w", p.ScanRate, ErrConfigInvalid))
		}
	}

	if p.Slot < 0 || p.Slot > 15 {
		violations = append(violations, errorf("slot: must be between 0 and 15, got %d: %w", p.Slot, ErrConfigInvalid))
	}

	if err := validateRetentionDays("retentionDays", p.RetentionDays); err != nil {
		violations = append(violations, err)
	}

	seen := make(map[string]bool, len(p.Tags))
	for j, tag := range p.Tags {
		if tag.Name == "" {
			violations = append(violations, errorf("tags[%d].name: must not be empty: %w", j, ErrConfigInvalid))
		} else if seen[tag.Name] {
			violations = append(violations, errorf("tags[%d].name: %q is repeated: %w", j, tag.Name, ErrConfigInvalid))
		}
		seen[tag.Name] = true
		if tag.Type == "" {
			violations = append(violations, errorf("tags[%d].type: must not be empty: %w", j, ErrConfigInvalid))
		} else if !validSparkplugType(tag.Type) {
			violations = append(violations, errorf("tags[%d].type: %q is not a supported Sparkplug B scalar type: %w", j, tag.Type, ErrConfigInvalid))
		}
		violations = append(violations, validateDeadband(j, tag)...)
		if err := validateRetentionDays(fmt.Sprintf("tags[%d].retentionDays", j), tag.RetentionDays); err != nil {
			violations = append(violations, err)
		}
		// tag.Writable is accepted without validation (PCS-CFG-5.1).
	}

	return violations
}

// validateRetentionDays checks a PLC or tag historian retention override (#85).
func validateRetentionDays(field string, days int) error {
	if days < 0 || days > MaxRetentionDays {
		return errorf("%s: must be between 0 and %d, got %d: %w", field, MaxRetentionDays, days, ErrConfigInvalid)
	}
	return nil
}

// validateDeadband checks the change-on-value deadband of tag j (#60).
func validateDeadband(j int, tag TagDef) []error {
	db := tag.Deadband
	var violations []error
	if math.IsNaN(db.Absolute) || math.IsInf(db.Absolute, 0) || db.Absolute < 0 {
		violations = append(violations, errorf("tags[%d].deadband.absolute: must be a finite number >= 0, got %v: %w", j, db.Absolute, ErrConfigInvalid))
	}
	if math.IsNaN(db.Percent) || db.Percent < 0 || db.Percent > 100 {
		violations = append(violations, errorf("tags[%d].deadband.percent: must be between 0 and 100, got %v: %w", j, db.Percent, ErrConfigInvalid))
	}
	if (db.Absolute != 0 || db.Percent != 0) && tag.Type != "" && validSparkplugType(tag.Type) && !numericTagTypes[tag.Type] {
		violations = append(violations, errorf("tags[%d].deadband: only numeric tag types support a deadband, got %q: %w", j, tag.Type, ErrConfigInvalid))
	}
	return violations
}

// prefixPLCViolations re-wraps each constituent of err (from ValidatePLC) with
// "plcs[i]." prepended, so Config.Validate produces messages like
// "plcs[0].address: must not be empty". Returns nil slice when err is nil.
func prefixPLCViolations(i int, err error) []error {
	if err == nil {
		return nil
	}
	// Unwrap the joined error into its constituent parts.
	type joinErr interface{ Unwrap() []error }
	if je, ok := err.(joinErr); ok {
		inner := je.Unwrap()
		out := make([]error, 0, len(inner))
		for _, e := range inner {
			out = append(out, errorf("plcs[%d].%w", i, e))
		}
		return out
	}
	// Single-error case (no Join was needed).
	return []error{errorf("plcs[%d].%w", i, err)}
}
