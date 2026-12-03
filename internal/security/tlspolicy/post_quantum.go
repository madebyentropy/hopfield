// package tlspolicy owns TLS key-agreement requirements shared by native
// transports and publisher visitor TLS. it depends only on crypto/tls, not on
// transport sessions, publisher lifetimes, or server composition.
package tlspolicy

import "crypto/tls"

// RequirePostQuantum returns an independent TLS 1.3 configuration that accepts
// only hybrid X25519 + ML-KEM-768 key agreement. dynamic server configurations
// receive the same requirement; neither caller settings nor Go debug defaults
// can silently enable a classical-only fallback. resumption is disabled so every
// connection establishes fresh hybrid keys, including after a policy cutover.
func RequirePostQuantum(config *tls.Config) *tls.Config {
	if config == nil {
		config = &tls.Config{}
	}
	result := config.Clone()
	ConfigurePostQuantum(result)
	return result
}

// ConfigurePostQuantum applies the policy to an unused, exclusively owned
// configuration. drivers that associate certificate loaders with a TLS config's
// pointer use this form; shared configurations must use RequirePostQuantum.
func ConfigurePostQuantum(config *tls.Config) {
	config.MinVersion = tls.VersionTLS13
	config.MaxVersion = tls.VersionTLS13
	config.CurvePreferences = []tls.CurveID{tls.X25519MLKEM768}
	config.SessionTicketsDisabled = true
	config.ClientSessionCache = nil
	config.WrapSession = nil
	config.UnwrapSession = nil
	if selectConfig := config.GetConfigForClient; selectConfig != nil {
		config.GetConfigForClient = func(hello *tls.ClientHelloInfo) (*tls.Config, error) {
			selected, err := selectConfig(hello)
			if selected == nil || err != nil {
				return nil, err
			}
			return RequirePostQuantum(selected), nil
		}
	}
}
