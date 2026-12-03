package daemon

import (
	"context"
	"errors"
	"time"

	controlstate "github.com/madebyentropy/tnl/internal/control/state"
	daemonconfig "github.com/madebyentropy/tnl/internal/daemon/config"
	"github.com/madebyentropy/tnl/internal/failure"
)

// ApplyIngressPool applies the same configuration as startup without starting
// listeners or workers.
func ApplyIngressPool(ctx context.Context, cfg daemonconfig.Config) error {
	if !cfg.Role.RunsControl() {
		return errors.New("ingress-pool apply requires control or standalone configuration")
	}
	database, err := openControlState(ctx, cfg)
	if err != nil {
		return err
	}
	defer database.Close()
	return configureIngressPool(ctx, database, cfg)
}

// configureIngressPool reconciles configured addresses and port inventory before
// starting workers or listeners. replicas must use the same configuration.
func configureIngressPool(ctx context.Context, database *controlstate.Database, cfg daemonconfig.Config) error {
	ports, err := cfg.ServicePortInventory()
	if err != nil {
		return err
	}
	if len(cfg.IngressIPv4Addresses)+len(cfg.IngressIPv6Addresses) == 0 {
		err = database.ConfigureIngressServicePorts(ctx, controlstate.PrimaryIngressPoolID, ports.Ranges())
	} else {
		err = database.ApplyPrimaryIngressPool(ctx, cfg.IngressIPv4Addresses, cfg.IngressIPv6Addresses, ports.Ranges(), time.Now())
	}
	if errors.Is(err, controlstate.ErrIngressPoolInvalid) || errors.Is(err, controlstate.ErrIngressPoolAddressMismatch) {
		return failure.Wrap("configure ingress pool", failure.ServerDNSConfigInvalid, err)
	}
	if errors.Is(err, controlstate.ErrServicePortsInUse) {
		return failure.Wrap("configure ingress pool (retain allocated and quarantined ports)", failure.ServerConfigInvalid, err)
	}
	return err
}
