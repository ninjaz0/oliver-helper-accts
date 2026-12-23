//go:build !practice

package main

import "github.com/ninjaz0/oliver-helper-accts/internal/signin"

func signinRules(raw string) *signin.Rules { return signin.RulesOr([]byte(raw)) }
