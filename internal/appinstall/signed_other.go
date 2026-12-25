//go:build !windows && (!darwin || !cgo)

package appinstall

import (
	"context"
	"errors"
)

func signedByOpenAI(context.Context, string) error {
	return errors.New("cannot check programs on this system")
}
