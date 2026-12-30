package domain

import "errors"

var ErrNotFound = errors.New("not found")

// ErrPasswordChanged means the password changed after it was checked
var ErrPasswordChanged = errors.New("password changed")
