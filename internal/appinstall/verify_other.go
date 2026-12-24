//go:build !darwin || !cgo

package appinstall

import (
	"context"
	"errors"
)

func verify(context.Context, string) error {
	return errors.New("cannot check the application without macOS and cgo")
}
