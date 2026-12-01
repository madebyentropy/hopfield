package maintenance

import (
	"context"
	"time"

	controlstate "github.com/madebyentropy/tnl/internal/control/state"
	"github.com/madebyentropy/tnl/internal/failure"
	"github.com/madebyentropy/tnl/internal/observability"
	"github.com/madebyentropy/tnl/internal/observability/operatorlog"
)

func RunServiceConnectivityMetrics(ctx context.Context, database *controlstate.Database, metrics *observability.Metrics) error {
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()
	for {
		attempt, cancel := context.WithTimeout(ctx, 5*time.Second)
		err := database.RefreshServiceConnectivity(attempt, metrics, time.Now())
		if err != nil && ctx.Err() == nil {
			operatorlog.ReportContext(attempt, "refresh service connectivity", failure.ServerWorkerFailed, "", err)
		}
		cancel()
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
	}
}
