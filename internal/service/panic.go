package service

import (
	"fmt"
	"log/slog"
	"runtime/debug"
)

// contained calls fn and turns a panic in it into an error. An unrecovered
// panic in a background loop ends the whole process. The run or deployment that
// caused it is claimed again when its lease expires, so it would take the
// control plane down again and again.
func contained(fn func() error) (err error) {
	defer func() {
		if value := recover(); value != nil {
			slog.Error("recovered from a panic", "panic", value, "stack", string(debug.Stack()))
			err = fmt.Errorf("panic: %v", value)
		}
	}()
	return fn()
}
