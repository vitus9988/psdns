//go:build unix

package selfupdate

import (
	"errors"
	"syscall"
)

func isReadOnlyFS(err error) bool {
	return errors.Is(err, syscall.EROFS)
}
