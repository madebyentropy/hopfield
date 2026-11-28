package maintenance

import (
	"context"
	"time"

	"github.com/madebyentropy/tnl/internal/failure"
	"github.com/madebyentropy/tnl/internal/observability"
	"github.com/madebyentropy/tnl/internal/observability/operatorlog"
	"github.com/madebyentropy/tnl/internal/workerloop"
)

type workloadCleanupStore interface {
	CleanupWorkloads(context.Context, time.Time, int) (int64, error)
}

func RunWorkloadCleanup(ctx context.Context, store workloadCleanupStore, metrics *observability.Metrics) error {
	return workerloop.Run(ctx, workerloop.Config{
		OperationTimeout: 5 * time.Second,
		IdleInterval:     time.Minute,
		Process: func(ctx context.Context) (bool, error) {
			count, err := store.CleanupWorkloads(ctx, time.Now(), 1000)
			metrics.ObserveCleanup("workloads", int(count), false, err)
			return count > 0, err
		},
		OnError: func(err error) {
			if ctx.Err() == nil {
				operatorlog.ReportContext(ctx, "clean up workload history", failure.ServerWorkerFailed, "", err)
			}
		},
	})
}
