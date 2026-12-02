package failure

import (
	"errors"
	"reflect"
)

// Only reports whether each cause chain reaches target. unlike errors.Is, a
// matching cancellation cannot hide an independent failure in a joined error.
func Only(err, target error) bool {
	return OnlyAny(err, target)
}

// OnlyAny reports whether each cause chain reaches one of the explicit targets.
// a known combination cannot hide a separate cause outside that set.
func OnlyAny(err error, targets ...error) bool {
	if err == nil {
		for _, target := range targets {
			if target == nil {
				return true
			}
		}
		return false
	}
	for _, target := range targets {
		if target != nil && reflect.TypeOf(target).Comparable() && err == target {
			return true
		}
	}
	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		children := joined.Unwrap()
		if len(children) == 0 {
			return false
		}
		for _, child := range children {
			if !OnlyAny(child, targets...) {
				return false
			}
		}
		return true
	}
	if wrapped := errors.Unwrap(err); wrapped != nil {
		return OnlyAny(wrapped, targets...)
	}
	for _, target := range targets {
		if errors.Is(err, target) {
			return true
		}
	}
	return false
}
