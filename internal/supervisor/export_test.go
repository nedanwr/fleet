package supervisor

import (
	"context"
	"log/slog"
)

// runTestWorker runs the worker when this test binary stands in for it.
var runTestWorker func(ctx context.Context, socket string, log *slog.Logger) error

// SetTestWorker is how the external test package provides runTestWorker.
func SetTestWorker(fn func(ctx context.Context, socket string, log *slog.Logger) error) {
	runTestWorker = fn
}
