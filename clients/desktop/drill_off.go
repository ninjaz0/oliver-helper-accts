//go:build !trial

package main

func drillCrash(string) bool  { return false }
func drillCall([]string) bool { return false }

func drillStep(_ string, step func(string, func() error) error) func(string, func() error) error {
	return step
}
func drillFault(string, string) bool { return false }
