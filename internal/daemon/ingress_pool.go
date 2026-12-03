package daemon

import (
	"context"
	"errors"
	"time"

	controlstate "github.com/madebyentropy/tnl/internal/control/state"
	daemonconfig "github.com/madebyentropy/tnl/internal/daemon/config"
	"github.com/madebyentropy/tnl/internal/failure"
)

// ApplyIngressPool changes durable addresses and port policy without starting listeners
// or workers. serving control processes only initialize or verify this policy.
func ApplyIngressPool(ctx context.Context, cfg daemonconfig.Config) error {
	if !cfg.Role.RunsControl() {
		return errors.New("ingress-pool apply requires control or standalone configuration")
	}
	ports, err := cfg.ServicePortInventory()
	if err != nil {
		return err
	}
	database, err := openControlState(ctx, cfg)
	if err != nil {
		return err
	}
	defer database.Close()
	if len(cfg.IngressIPv4Addresses)+len(cfg.IngressIPv6Addresses) == 0 {
		return database.ConfigureIngressServicePorts(ctx, controlstate.PrimaryIngressPoolID, ports.Ranges())
	}
	err = database.ApplyPrimaryIngressPool(ctx, cfg.IngressIPv4Addresses, cfg.IngressIPv6Addresses, ports.Ranges(), time.Now())
	if errors.Is(err, controlstate.ErrIngressPoolInvalid) || errors.Is(err, controlstate.ErrIngressPoolAddressMismatch) {
		return failure.Wrap("apply ingress pool", failure.ServerDNSConfigInvalid, err)
	}
	return err
}
