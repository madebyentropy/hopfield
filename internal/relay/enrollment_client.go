package relay

import (
	"net/http"

	"github.com/madebyentropy/tnl/internal/transport/controlauth"
	relayv1 "github.com/madebyentropy/tnl/pkg/api/control/private/relay/v1"
)

// NewEnrollingHTTPControlClient enrolls directly with private control before the
// first registration. ordinary operations use only the process-run credential.
func NewEnrollingHTTPControlClient(controlURL string, controlHTTP *http.Client, credential string) (*HTTPControlClient, error) {
	auth, err := controlauth.New(controlURL, credential, controlHTTP)
	if err != nil {
		return nil, err
	}
	client, err := relayv1.NewClientWithResponses(controlURL, relayv1.WithHTTPClient(auth))
	if err != nil {
		return nil, err
	}
	return &HTTPControlClient{client: client, enrollment: auth}, nil
}
