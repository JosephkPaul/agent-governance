package gateway

import (
	"context"
	json "encoding/json/v2"
	"errors"
	"math"
	"net/http"
	"strconv"
	"time"

	"github.com/JosephkPaul/agent-governance/internal/access"
	"github.com/JosephkPaul/agent-governance/internal/backend"
	"github.com/JosephkPaul/agent-governance/internal/budget"
	"github.com/JosephkPaul/agent-governance/internal/llm"
)

// Codes of the errors that agents can get besides the ones of package access.
const (
	codeInvalid      = "invalid_request"
	codeTooLarge     = "request_too_large"
	codeNoModel      = "model_not_found"
	codeDenied       = "policy_denied"
	codeApproval     = "approval_required"
	codeBudget       = "budget_exceeded"
	codeContext      = "context_length_exceeded"
	codeLoop         = "loop_detected"
	codeStepLimit    = "step_limit_reached"
	codeUnavailable  = "model_unavailable"
	codeInternal     = "internal_error"
	codeInterrupted  = "answer_interrupted"
	statusClientGone = 499
)

// refusalOf turns any error into something that an agent can be told.
func refusalOf(ctx context.Context, err error) *access.Refusal {
	var refusal *access.Refusal
	if cause := context.Cause(ctx); cause != nil && errors.As(cause, &refusal) {
		return refusal // the agent was stopped while the request ran
	}
	var exceeded *budget.Exceeded
	var unavailable *backend.Unavailable
	var tooLarge *http.MaxBytesError
	switch {
	case errors.As(err, &refusal):
		return refusal
	case errors.As(err, &exceeded):
		r := access.Refuse(http.StatusTooManyRequests, codeBudget, "The request was not sent: %s.", exceeded)
		if !exceeded.Resets.IsZero() {
			r.RetryAfter = time.Until(exceeded.Resets)
		}
		return r
	case errors.As(err, &unavailable):
		r := access.Refuse(http.StatusServiceUnavailable, codeUnavailable, "No model server could answer: %s", unavailable.Reason())
		r.RetryAfter = max(unavailable.RetryAfter, time.Second)
		return r
	case errors.As(err, &tooLarge):
		return access.Refuse(http.StatusRequestEntityTooLarge, codeTooLarge, "The request is larger than %d MB.", tooLarge.Limit>>20)
	case errors.Is(err, context.Canceled):
		return access.Refuse(statusClientGone, codeInterrupted, "The client closed the connection.")
	}
	return nil
}

// fail answers with an error in the format of the API.
func (g *Gateway) fail(ctx context.Context, w http.ResponseWriter, api llm.API, err error) {
	r := refusalOf(ctx, err)
	if r == nil {
		g.Log.Error("a request failed", "error", err)
		r = access.Refuse(http.StatusInternalServerError, codeInternal, "The gateway could not process the request.")
	}
	g.Metrics.Refusals.WithLabelValues(r.Code).Inc()
	h := w.Header()
	if r.RetryAfter > 0 {
		h.Set("Retry-After", strconv.Itoa(int(math.Ceil(r.RetryAfter.Seconds()))))
	}
	if r.Code == codeBudget {
		h.Set("X-Should-Retry", "false") // the official client libraries retry every 429 otherwise
	}
	if r.Status == http.StatusUnauthorized {
		h.Set("WWW-Authenticate", `Bearer realm="agentgov"`)
	}
	writeJSON(w, r.Status, errorBody(api, r))
}

// errorBody returns the error in the format that clients of the API expect.
func errorBody(api llm.API, r *access.Refusal) any {
	kind := "invalid_request_error"
	switch {
	case r.Status == http.StatusUnauthorized:
		kind = "authentication_error"
	case r.Status == http.StatusForbidden:
		kind = "permission_error"
	case r.Status == http.StatusNotFound:
		kind = "not_found_error"
	case r.Status == http.StatusTooManyRequests:
		kind = "rate_limit_error"
	case r.Status >= 500:
		kind = "api_error"
	}
	if api == llm.MessagesAPI {
		return map[string]any{"type": "error", "error": map[string]any{"type": kind, "message": r.Message, "code": r.Code}}
	}
	return map[string]any{"error": map[string]any{"message": r.Message, "type": kind, "param": nil, "code": r.Code}}
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.MarshalWrite(w, v)
}
