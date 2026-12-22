//go:build !windows

package storage

import "errors"

// copyJunction always fails; junctions exist only on Windows
func copyJunction(src, dst string) error {
	return errors.ErrUnsupported
}
