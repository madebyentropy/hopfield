// Package process owns scoped enrollment and private-control process credentials.
// role APIs consume its credentials; deployment-specific inventory stays outside control.
package process

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"

	"github.com/madebyentropy/tnl/internal/failure"
	"github.com/madebyentropy/tnl/internal/naming"
	"github.com/madebyentropy/tnl/internal/region"
	"github.com/madebyentropy/tnl/internal/serverhttp"
)

const credentialPrefix = "pc1."
const maxCredentialBytes = 4096

// Entry authorizes a group of processes, never a fixed process identity.
// ingress entries use PoolID; relay entries use ServiceID, Hostname and RelayAddress.
type Entry struct {
	Role         string `json:"role"`
	Region       string `json:"region"`
	PoolID       string `json:"pool_id,omitempty"`
	ServiceID    string `json:"service_id,omitempty"`
	Hostname     string `json:"hostname,omitempty"`
	RelayAddress string `json:"relay_address,omitempty"`
	Credential   string `json:"credential"`
}

type enrollmentKey struct {
	entry      Entry
	secret     serverhttp.BearerSecrets
	signingKey [32]byte
}

type Registry struct{ keys []enrollmentKey }

func (registry Registry) Valid() bool { return len(registry.keys) != 0 }

func Parse(data []byte) (Registry, error) {
	invalid := func(err error) (Registry, error) {
		return Registry{}, failure.Wrap("configure process enrollment", failure.ServerConfigInvalid, err)
	}
	var entries []Entry
	if err := decodeStrict(data, &entries); err != nil {
		return invalid(err)
	}
	if len(entries) == 0 {
		return invalid(errors.New("at least one enrollment key is required"))
	}
	var result Registry
	for _, entry := range entries {
		if !region.ID(entry.Region).Valid() {
			return invalid(errors.New("enrollment region is invalid"))
		}
		switch entry.Role {
		case "ingress":
			if !serverhttp.ValidIdentifiers(entry.PoolID) || entry.ServiceID != "" || entry.Hostname != "" || entry.RelayAddress != "" {
				return invalid(errors.New("ingress enrollment requires only a pool, region and credential"))
			}
		case "relay":
			host, err := naming.CanonicalizeHostname(entry.Hostname)
			addressHost, port, addressErr := net.SplitHostPort(entry.RelayAddress)
			number, portErr := strconv.ParseUint(port, 10, 16)
			if err != nil || host != entry.Hostname || addressErr != nil || addressHost != host ||
				portErr != nil || number == 0 || strconv.FormatUint(number, 10) != port ||
				!serverhttp.ValidIdentifiers(entry.ServiceID) || entry.PoolID != "" {
				return invalid(errors.New("relay enrollment requires a service, region, hostname, address and credential"))
			}
		default:
			return invalid(errors.New("enrollment role must be ingress or relay"))
		}
		secret, err := serverhttp.NewBearerSecrets(entry.Credential, "")
		if err != nil {
			return invalid(err)
		}
		for _, key := range result.keys {
			if key.secret.Matches(entry.Credential) {
				return invalid(errors.New("enrollment credentials must be distinct"))
			}
			if entry.Role == "relay" && key.entry.Role == "relay" &&
				(entry.ServiceID == key.entry.ServiceID || entry.Hostname == key.entry.Hostname || entry.RelayAddress == key.entry.RelayAddress) {
				return invalid(errors.New("relay services must have distinct identities and addresses"))
			}
		}
		result.keys = append(result.keys, enrollmentKey{entry: entry, secret: secret,
			signingKey: sha256.Sum256([]byte("tnl:process-credential:v1:" + entry.Credential))})
	}
	return result, nil
}

func decodeStrict(data []byte, target any) error {
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(target); err != nil {
		return err
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		return errors.New("expected one JSON value")
	}
	return nil
}

type scope struct {
	Role               string   `json:"role"`
	Region             string   `json:"region"`
	GroupID            string   `json:"group_id"`
	ProcessID          string   `json:"process_id"`
	RunID              string   `json:"run_id"`
	Hostname           string   `json:"hostname,omitempty"`
	RelayAddress       string   `json:"relay_address,omitempty"`
	RegistrationDigest [32]byte `json:"registration_digest"`
}

func (k enrollmentKey) permits(s scope) bool {
	group := k.entry.PoolID
	if k.entry.Role == "relay" {
		group = k.entry.ServiceID
	}
	return s.Role == k.entry.Role && s.Region == k.entry.Region && s.GroupID == group && s.Hostname == k.entry.Hostname && s.RelayAddress == k.entry.RelayAddress &&
		serverhttp.ValidIdentifiers(s.ProcessID, s.RunID)
}

func (k enrollmentKey) credential(s scope) (string, error) {
	message, err := json.Marshal(s)
	if err != nil {
		return "", err
	}
	payload := base64.RawURLEncoding.EncodeToString(message)
	hash := hmac.New(sha256.New, k.signingKey[:])
	hash.Write([]byte(credentialPrefix + payload))
	return credentialPrefix + payload + "." + base64.RawURLEncoding.EncodeToString(hash.Sum(nil)), nil
}

type scopeContext struct{}

func (registry Registry) AuthenticateProcess(r *http.Request, role string) (*http.Request, bool) {
	headers := r.Header.Values("Authorization")
	if len(headers) != 1 || len(headers[0]) > maxCredentialBytes+7 {
		return nil, false
	}
	token, ok := strings.CutPrefix(headers[0], "Bearer "+credentialPrefix)
	if !ok {
		return nil, false
	}
	payload, signature, ok := strings.Cut(token, ".")
	if !ok {
		return nil, false
	}
	message, err := base64.RawURLEncoding.Strict().DecodeString(payload)
	if err != nil || base64.RawURLEncoding.EncodeToString(message) != payload {
		return nil, false
	}
	mac, err := base64.RawURLEncoding.Strict().DecodeString(signature)
	if err != nil || len(mac) != sha256.Size || base64.RawURLEncoding.EncodeToString(mac) != signature {
		return nil, false
	}
	for _, key := range registry.keys {
		hash := hmac.New(sha256.New, key.signingKey[:])
		hash.Write([]byte(credentialPrefix + payload))
		if !hmac.Equal(mac, hash.Sum(nil)) {
			continue
		}
		var claims scope
		if decodeStrict(message, &claims) != nil || claims.Role != role || !key.permits(claims) {
			return nil, false
		}
		return r.WithContext(context.WithValue(r.Context(), scopeContext{}, claims)), true
	}
	return nil, false
}

// Allowed leaves standalone's trusted in-process clients unscoped. HTTP role
// handlers must authenticate every request before invoking their operations.
func Allowed(ctx context.Context, id, run, group string) bool {
	scope, ok := ctx.Value(scopeContext{}).(scope)
	return !ok || (id == "" || id == scope.ProcessID) && (run == "" || run == scope.RunID) && (group == "" || group == scope.GroupID)
}

func AllowedHostname(ctx context.Context, hostname string) bool {
	scope, ok := ctx.Value(scopeContext{}).(scope)
	return !ok || scope.Hostname == hostname
}

func registrationDigest(registration any) [32]byte {
	message, _ := json.Marshal(registration)
	return sha256.Sum256(message)
}

func AllowedRegistration(ctx context.Context, registration any) bool {
	scope, ok := ctx.Value(scopeContext{}).(scope)
	return !ok || scope.RegistrationDigest == registrationDigest(registration)
}

func Denied() error {
	return serverhttp.NewProblemError(http.StatusForbidden, "unauthenticated", "process credential does not authorize this operation")
}
