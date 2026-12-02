package reporting

import "context"

// keep both original contexts and join the only cancellation callback.
func joinContext(parent, sender context.Context) (context.Context, func()) {
	ctx, cancel := context.WithCancelCause(parent)
	stopDeadline := func() {}
	if deadline, ok := sender.Deadline(); ok {
		ctx, stopDeadline = context.WithDeadline(ctx, deadline)
	}
	done := make(chan struct{})
	stop := context.AfterFunc(sender, func() {
		defer close(done)
		cancel(context.Cause(sender))
	})
	if sender.Err() != nil {
		cancel(context.Cause(sender))
	}
	return ctx, func() {
		if !stop() {
			<-done
		}
		stopDeadline()
		cancel(context.Canceled)
	}
}
