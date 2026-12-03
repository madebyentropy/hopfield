package process

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/madebyentropy/tnl/internal/failure"
)

const enrollmentToken = "test-process-enrollment-credential-abcdef0123456789"
const testServices = `[{"role":"relay","service_id":"relay-a","region":"local","hostname":"relay-a.example.test","relay_address":"relay-a.example.test:443","credential":"` + enrollmentToken + `"}]`

func TestInvalidRelayServicesFailClosed(t *testing.T) {
	for name, data := range map[string]string{
		"empty":                 "[]",
		"missing role":          strings.Replace(testServices, `"role":"relay",`, "", 1),
		"cross-role fields":     strings.Replace(testServices, `"role":"relay"`, `"role":"relay","pool_id":"ingress-a"`, 1),
		"duplicate":             testServices[:len(testServices)-1] + "," + testServices[1:],
		"fixed process":         strings.Replace(testServices, `"service_id"`, `"relay_id":"node-1","service_id"`, 1),
		"old enrollment switch": strings.Replace(testServices, `"service_id"`, `"enrollment":true,"service_id"`, 1),
		"trailing data":         testServices + "[]",
		"invalid region":        strings.Replace(testServices, `"local"`, `"us-east-1"`, 1),
		"address mismatch":      strings.Replace(testServices, `"relay-a.example.test:443"`, `"other.example.test:443"`, 1),
	} {
		t.Run(name, func(t *testing.T) {
			services, err := Parse([]byte(data))
			reason, def, ok := failure.Describe(err)
			if !ok || reason != failure.ServerConfigInvalid || def.Retry != failure.RetryAfterChange ||
				services.Valid() || errors.Unwrap(err) == nil {
				t.Fatal("invalid services did not fail closed", err)
			}
			if strings.Contains(failure.SafeMessage(err, failure.Unexpected), enrollmentToken) {
				t.Fatal("invalid services exposed a credential")
			}
		})
	}
	_, err := Parse([]byte(enrollmentToken))
	var cause *json.SyntaxError
	if !errors.As(err, &cause) || !errors.Is(err, cause) {
		t.Fatal("invalid JSON lost its cause", err)
	}
}
