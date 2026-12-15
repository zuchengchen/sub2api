package service

import (
	"errors"

	"github.com/gin-gonic/gin"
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
	appendOpsUpstreamError(a.Ops, OpsUpstreamErrorEvent{
		Platform: account.Platform, AccountID: account.ID,
		ProxyID: opsUpstreamProxyID(account), ProxyName: opsUpstreamProxyName(account),
		UpstreamStatusCode: f.StatusCode, Kind: "http_error", Stage: "live_create",
		Message: "Live call creation rejected upstream",
	})
}
