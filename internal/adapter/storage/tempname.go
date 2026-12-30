package storage

import (
	cryptorand "crypto/rand"
	"path"
	"regexp"
)

const tempPrefix = ".onyx-tmp-"

var tempNameRE = regexp.MustCompile(`^\.onyx-tmp-([0-9a-f]{16}|[A-Z2-7]{26})$`)

// TempName returns a fresh name for a half-written file or folder
func TempName() string {
	return tempPrefix + cryptorand.Text()
}

// IsTempName reports whether name was made by TempName or an older version of it
func IsTempName(name string) bool {
	return tempNameRE.MatchString(name)
}

// RemoveTemp deletes a leftover temp entry. No-op for any other name.
func (s *LocalStorage) RemoveTemp(p string) error {
	p = cleanPath(p)
	if !IsTempName(path.Base(p)) {
		return nil
	}
	return s.root.RemoveAll(p)
}
