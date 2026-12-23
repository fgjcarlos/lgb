// Package sqlutil holds the small SQLite helpers shared by the stores.
package sqlutil

import "strings"

// BoolToInt converts a Go bool to a SQLite integer (0/1).
func BoolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// IsUniqueViolation reports whether err is a UNIQUE constraint failure.
func IsUniqueViolation(err error) bool {
	return err != nil && strings.Contains(err.Error(), "UNIQUE constraint failed")
}
