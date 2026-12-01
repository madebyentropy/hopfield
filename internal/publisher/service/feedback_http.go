//go:build !js || !wasm

package service

import (
	"errors"
	"net/http"

	clientcontrol "github.com/madebyentropy/tnl/internal/client/control"
	"github.com/madebyentropy/tnl/internal/httpjson"
	"github.com/madebyentropy/tnl/internal/naming/opaqueid"
	controlv1 "github.com/madebyentropy/tnl/pkg/api/control/public/v1"
	publisherv1 "github.com/madebyentropy/tnl/pkg/api/publisher/browser/v1"
)

type feedbackAccessContextKey struct{}

// feedbackHTTP binds generated routes after the publisher's preview access gate.
type feedbackHTTP struct{ runtime *feedbackRuntime }

var _ publisherv1.ServerInterface = (*feedbackHTTP)(nil)

func feedbackHTTPAccess(response http.ResponseWriter, request *http.Request) (controlv1.FeedbackReviewerAccess, bool) {
	access, ok := request.Context().Value(feedbackAccessContextKey{}).(controlv1.FeedbackReviewerAccess)
	if !ok {
		http.Error(response, "feedback requires current preview access", http.StatusForbidden)
	}
	return access, ok
}

func (h *feedbackHTTP) GetBrowserAccessStatus(response http.ResponseWriter, request *http.Request) {
	result, ok := request.Context().Value(accessStatusContextKey{}).(accessStatusResult)
	if !ok {
		http.NotFound(response, request)
		return
	}
	writePreviewAccessStatus(response, result)
}

func (h *feedbackHTTP) ListBrowserFeedback(response http.ResponseWriter, request *http.Request, params publisherv1.ListBrowserFeedbackParams) {
	if access, ok := feedbackHTTPAccess(response, request); ok {
		h.runtime.list(response, request, access, params)
	}
}

func (h *feedbackHTTP) CreateBrowserFeedbackReport(response http.ResponseWriter, request *http.Request, _ publisherv1.CreateBrowserFeedbackReportParams) {
	if access, ok := feedbackHTTPAccess(response, request); ok {
		h.runtime.create(response, request, access)
	}
}

func (h *feedbackHTTP) GetBrowserFeedbackEvidence(response http.ResponseWriter, request *http.Request) {
	access, ok := feedbackHTTPAccess(response, request)
	if !ok {
		return
	}
	if _, err := h.runtime.authorize(request.Context(), access, "read"); err != nil {
		h.runtime.writeResult(response, nil, err)
		return
	}
	httpjson.Write(response, http.StatusOK, publisherv1.BrowserFeedbackEvidence{SchemaVersion: 1, FailedRequests: h.runtime.evidenceForBrowser(request)})
}

func (h *feedbackHTTP) GetBrowserFeedbackSession(response http.ResponseWriter, request *http.Request) {
	access, ok := feedbackHTTPAccess(response, request)
	if !ok {
		return
	}
	result := publisherv1.BrowserFeedbackSession{ServiceId: h.runtime.serviceID}
	if access.BrowserCookieSecret == nil {
		httpjson.Write(response, http.StatusOK, result)
		return
	}
	read, err := h.runtime.authorize(request.Context(), access, "read")
	if err != nil {
		h.runtime.writeResult(response, nil, err)
		return
	}
	result.SignedIn, result.ReadAllowed = true, true
	result.IdentityId, result.DisplayName = read.Author.IdentityId, &read.Author.DisplayName
	write, err := h.runtime.authorize(request.Context(), access, "report")
	if err == nil {
		result.WriteAllowed = write.Author.IdentityId != nil && *write.Author.IdentityId == *read.Author.IdentityId
	} else {
		var problem *clientcontrol.ProblemError
		if !errors.As(err, &problem) || problem.Status != http.StatusForbidden {
			h.runtime.writeResult(response, nil, err)
			return
		}
	}
	httpjson.Write(response, http.StatusOK, result)
}

func feedbackHTTPID(response http.ResponseWriter, request *http.Request, id string) bool {
	if !opaqueid.Valid(id, opaqueid.FeedbackPrefix) {
		http.NotFound(response, request)
		return false
	}
	return true
}

func (h *feedbackHTTP) GetBrowserFeedbackThread(response http.ResponseWriter, request *http.Request, id publisherv1.FeedbackID) {
	if access, ok := feedbackHTTPAccess(response, request); ok && feedbackHTTPID(response, request, id) {
		h.runtime.read(response, request, id, access)
	}
}

func (h *feedbackHTTP) ListBrowserFeedbackEvents(response http.ResponseWriter, request *http.Request, id publisherv1.FeedbackID, params publisherv1.ListBrowserFeedbackEventsParams) {
	if access, ok := feedbackHTTPAccess(response, request); ok && feedbackHTTPID(response, request, id) {
		h.runtime.events(response, request, id, access, params.AfterCursor)
	}
}

func (h *feedbackHTTP) AppendBrowserFeedbackEvent(response http.ResponseWriter, request *http.Request, id publisherv1.FeedbackID, _ publisherv1.AppendBrowserFeedbackEventParams) {
	if access, ok := feedbackHTTPAccess(response, request); ok && feedbackHTTPID(response, request, id) {
		h.runtime.reply(response, request, id, access)
	}
}
