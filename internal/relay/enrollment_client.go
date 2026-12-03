package relay

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"sync"
	"sync/atomic"
	"time"

	"github.com/madebyentropy/tnl/internal/serverhttp"
	relayv1 "github.com/madebyentropy/tnl/pkg/api/control/private/relay/v1"
)

// NewEnrollingHTTPControlClient obtains an exact-process credential from a
// deployment's endpoint-verifying enrollment authority. the authority credential
// is sent only to that endpoint, never to ordinary control operations.
func NewEnrollingHTTPControlClient(controlURL string, controlHTTP *http.Client, enrollmentURL, credential string, enrollmentHTTP *http.Client) (*HTTPControlClient, error) {
	endpoint, err := url.Parse(enrollmentURL)
	if err != nil || endpoint.Scheme != "https" || endpoint.Host == "" || endpoint.User != nil || endpoint.Fragment != "" ||
		controlHTTP == nil || enrollmentHTTP == nil || credential == "" {
		return nil, errors.New("relay enrollment requires an HTTPS authority, credential and HTTP clients")
	}
	control := *controlHTTP
	control.Timeout = 30 * time.Second
	control.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	authority := *enrollmentHTTP
	authority.Timeout = 30 * time.Second
	authority.CheckRedirect = control.CheckRedirect
	auth := &relayCredentialClient{base: &control}
	client, err := relayv1.NewClientWithResponses(controlURL, relayv1.WithHTTPClient(auth))
	if err != nil {
		return nil, err
	}
	return &HTTPControlClient{client: client, enrollment: &relayEnrollmentClient{
		http: &authority, url: enrollmentURL, credential: credential, auth: auth,
	}}, nil
}

type relayCredentialClient struct {
	base  *http.Client
	token atomic.Pointer[string]
}

func (c *relayCredentialClient) Do(r *http.Request) (*http.Response, error) {
	token := c.token.Load()
	if token == nil {
		return nil, errors.New("relay process has not enrolled")
	}
	copy := r.Clone(r.Context())
	copy.Header.Set("Authorization", "Bearer "+*token)
	return c.base.Do(copy)
}

type relayEnrollmentClient struct {
	mu              sync.Mutex
	http            *http.Client
	url, credential string
	auth            *relayCredentialClient
	registration    []byte
}

func (c *relayEnrollmentClient) enroll(ctx context.Context, registration relayv1.RelayRegistration) error {
	body, err := json.Marshal(registration)
	if err != nil {
		return err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.registration != nil {
		if !bytes.Equal(c.registration, body) {
			return errors.New("relay enrollment registration changed within a process run")
		}
		return nil
	}
	r, err := http.NewRequestWithContext(ctx, http.MethodPost, c.url, bytes.NewReader(body))
	if err != nil {
		return err
	}
	r.Header.Set("Authorization", "Bearer "+c.credential)
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Accept", "application/json")
	response, err := c.http.Do(r)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return serverhttp.NewProblemError(response.StatusCode, "unauthenticated", "relay process enrollment was not accepted")
	}
	body, err = io.ReadAll(io.LimitReader(response.Body, 16385))
	if err != nil {
		return err
	}
	var enrollment relayv1.RelayEnrollment
	if len(body) > 16384 || json.Unmarshal(body, &enrollment) != nil || len(enrollment.Credential) < 32 || len(enrollment.Credential) > 12000 {
		return errors.New("relay enrollment returned an invalid process credential")
	}
	c.auth.token.Store(&enrollment.Credential)
	c.registration, err = json.Marshal(registration)
	return err
}
