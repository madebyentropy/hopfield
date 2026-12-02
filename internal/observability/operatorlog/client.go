package operatorlog

import (
	"context"
	"log/slog"
)

type clientOutputKey struct{}

type clientOutput struct {
	debug bool
	write func(string)
}

// WithClientOutput gives native client commands ownership of diagnostic presentation.
func WithClientOutput(ctx context.Context, debug bool, write func(string)) context.Context {
	return context.WithValue(ctx, clientOutputKey{}, clientOutput{debug: debug, write: write})
}

// ClientDebug retains operational output for consumers without a client renderer.
func ClientDebug(ctx context.Context) bool {
	output, ok := ctx.Value(clientOutputKey{}).(clientOutput)
	return !ok || output.debug
}

func ClientLine(ctx context.Context, summary, event string, fields ...slog.Attr) {
	output, ok := ctx.Value(clientOutputKey{}).(clientOutput)
	if !ok || output.debug {
		Line(ctx, event, fields...)
	} else if summary != "" {
		output.write(summary)
	}
}
