package public

import (
	"context"
	"errors"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/madebyentropy/tnl/internal/control/reporting"
	controlstate "github.com/madebyentropy/tnl/internal/control/state"
)

func TestServiceReportingCapacityDoesNotHideIndependentFailures(t *testing.T) {
	private := errors.New("private driver detail")
	for _, test := range []struct {
		err    error
		status int
		retry  string
	}{
		{reporting.ErrFull, 503, "1"},
		{reporting.ErrClosed, 503, "1"},
		{controlstate.ErrServiceAuditAccess, 403, ""},
		{errors.Join(reporting.ErrFull, private), 500, ""},
		{&controlstate.RollbackFailure{OperationErr: controlstate.ErrServiceAuditAccess, RollbackErr: private}, 500, ""},
	} {
		response := httptest.NewRecorder()
		serviceAuditError(context.Background(), response, test.err)
		if response.Code != test.status || response.Header().Get("Retry-After") != test.retry || strings.Contains(response.Body.String(), private.Error()) {
			t.Fatal("reporting capacity classification hid a fault or exposed its cause", response.Code, response.Body.String())
		}
	}
}
