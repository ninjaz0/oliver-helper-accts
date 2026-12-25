//go:build !windows && (!darwin || !cgo)

package appinstall

import (
	"context"
	"errors"
)

func officialProgram(context.Context, string, string) error {
	return errors.New("cannot check programs on this system")
}
