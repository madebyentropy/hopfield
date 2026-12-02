package state

// retain a driver parse failure without printing its URL or
// parameters. configuration inspection must not expose connection credentials.
type PoolConfigError struct {
	cause error
}

func (*PoolConfigError) Error() string   { return "PostgreSQL pool URL parameters are invalid" }
func (e *PoolConfigError) Unwrap() error { return e.cause }

// check URL parameters and work limits without opening connections.
func (p PoolConfig) Validate() error {
	config, err := p.pgxConfig()
	if err != nil {
		return &PoolConfigError{cause: err}
	}
	if _, err := p.PublicationAdmission.admission(config.MaxConns); err != nil {
		return err
	}
	_, err = p.WorkPools.split(config)
	return err
}
