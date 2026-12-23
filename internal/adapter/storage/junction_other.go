//go:build !windows

package storage

import "errors"

// CopyJunction always fails; junctions exist only on Windows
func CopyJunction(src, dst string) error {
	return errors.ErrUnsupported
}
