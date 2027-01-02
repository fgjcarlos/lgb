package sparkplug

// SetMaxUnconfirmed lowers the bound of the unconfirmed changes.
func SetMaxUnconfirmed(e *EdgeNode, n int) {
	e.pubMu.Lock()
	defer e.pubMu.Unlock()
	e.maxUnconfirmed = n
}
