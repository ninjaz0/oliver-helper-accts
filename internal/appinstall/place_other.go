//go:build !darwin

package appinstall

import (
	"context"
	"errors"
)

func appleSilicon() bool                            { return false }
func applicationDirs() []string                     { return nil }
func attach(context.Context, string, string) error  { return errors.ErrUnsupported }
func detach(context.Context, string, bool) error    { return errors.ErrUnsupported }
func checkImage(context.Context, string) error      { return errors.ErrUnsupported }
func copyApp(context.Context, string, string) error { return errors.ErrUnsupported }
