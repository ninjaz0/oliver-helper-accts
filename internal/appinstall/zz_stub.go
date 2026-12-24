package appinstall

import "context"

type placer struct{}

func newPlacer(string) *placer                                 { return &placer{} }
func (*placer) install(context.Context, string) (Found, error) { return Found{}, errBroken }
func (*placer) sweep()                                         {}
func appleSilicon() bool                                       { return false }
