//go:build !windows

package supervisor

// portOwner is Windows-only for now; elsewhere a conflict message falls back to
// the generic "another program" wording.
func portOwner(network, addr string) string { return "" }
