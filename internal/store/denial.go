package store

import (
	"errors"
	"fmt"
)

// CodedError retains the existing errors.Is contract and localized message.
type CodedError struct {
	Code string
	Err  error
}

func (e *CodedError) Error() string { return e.Err.Error() }
func (e *CodedError) Unwrap() error { return e.Err }

func conflict(code, message string) error {
	return coded(ErrConflict, code, message)
}

// coded adds a stable code that a page can act on.
func coded(kind error, code, message string) error {
	return &CodedError{Code: code, Err: fmt.Errorf("%w: %s", kind, message)}
}

func DenialCode(err error) string {
	var e *CodedError
	var p *PoolConflict
	switch {
	case errors.As(err, &e):
		return e.Code
	case errors.As(err, &p):
		return p.Code
	case errors.Is(err, ErrBudgetData):
		return "budget_pending"
	case errors.Is(err, ErrPoolBudget):
		return "pool_budget"
	case errors.Is(err, ErrAccountBudget):
		return "account_budget"
	case errors.Is(err, ErrBudgetDevice):
		return "budget_device"
	}
	return ""
}

func checkGrantHealth(status string) error {
	switch status {
	case HealthBanned, HealthAuthInvalid:
		return conflict(status, "该账号当前处于异常状态，不可分配")
	}
	return nil
}
