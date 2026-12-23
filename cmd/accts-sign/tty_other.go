//go:build !darwin && !linux

package main

import (
	"errors"
	"os"
)

// Releases are made on a Mac.
const terminal = ""

func hideEcho(*os.File) (func() error, error) { return nil, errors.ErrUnsupported }
