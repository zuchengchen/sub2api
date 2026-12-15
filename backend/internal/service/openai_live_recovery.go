package service

import (
	"bytes"
	"errors"
	"io"
	"net"
	"net/http"
	"syscall"

	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
)

var ErrLiveOverloadQueue = errors.New("live call overload queue unavailable")

// LiveCreateAdmission is request-local. It is never saved with a Live call.
type LiveCreateAdmission struct {
	Budget  *OpenAIRecoveryBudget
	Ops     *gin.Context
	Allow   func(target string) bool
	Observe func(target string, account *Account, overloaded, success bool)
}

func (a LiveCreateAdmission) recordFailure(account *Account, target string, f *UpstreamFailoverError) {
	if a.Observe != nil {
		a.Observe(target, account, f.IsOpenAICapacityShed(), false)
	}
	if a.Ops == nil {
		return
	}
	// Never copy session descriptions, attestation or upstream bodies to Ops.
	kind, message := "http_error", "Live call creation rejected upstream"
	if f.Reason == liveCreateIncompleteReason {
		kind, message = "request_error", "Live call creation outcome could not be verified"
	}
	appendOpsUpstreamError(a.Ops, OpsUpstreamErrorEvent{
		Platform: account.Platform, AccountID: account.ID,
		ProxyID: opsUpstreamProxyID(account), ProxyName: opsUpstreamProxyName(account),
		UpstreamStatusCode: f.StatusCode, Kind: kind, Stage: "live_create",
		Message: message,
	})
}

// A Live POST creates a call. Once it may have reached the provider, an
// unreadable reply cannot authorize another creation on a different account.
const liveCreateIncompleteReason GatewayFailureReason = "live_create_incomplete"

func liveCreateIncomplete(resp *http.Response) *UpstreamFailoverError {
	f := &UpstreamFailoverError{Reason: liveCreateIncompleteReason, NextAccountAction: NextAccountStop}
	if resp != nil {
		f.StatusCode = resp.StatusCode
		f.UpstreamRetryAfter, _ = parseUpstreamRetryAfterDelay(resp.Header, nil)
	}
	return f
}

func liveCreateDialFailed(err error) bool {
	var op *net.OpError
	var dns *net.DNSError
	return (errors.As(err, &op) && op.Op == "dial") || errors.As(err, &dns) || errors.Is(err, syscall.ECONNREFUSED)
}

func liveCreateHasExecutionEvidence(headers http.Header, body []byte) bool {
	if len(headers.Values("Location")) > 0 || bytes.HasPrefix(bytes.TrimSpace(body), []byte("v=")) {
		return true
	}
	for _, field := range []string{"call_id", "sdp", "usage", "response.call_id", "response.sdp", "response.usage"} {
		if gjson.GetBytes(body, field).Exists() {
			return true
		}
	}
	return false
}

type liveCreateRequestKey struct{}

// Preserve a failed 401 preview across the transport's authentication check.
// A reader may report an error once and then a clean EOF.
type liveCreateReadError struct {
	io.Closer
	err error
}

func (b liveCreateReadError) Read([]byte) (int, error) { return 0, b.err }
