//go:build !unix

package selfupdate

func isReadOnlyFS(error) bool { return false }
