package service

import (
	"errors"
	"net/http"

	"github.com/gin-gonic/gin"
)

func writeSIWCGatewayEligibilityRejection(c *gin.Context, account *Account, resp *http.Response, messages bool) error {
	MarkResponseCommitted(c)
	setOpsUpstreamError(c, resp.StatusCode, siwcNotEligibleCode, "")
	c.Set(OpsUpstreamErrorDetailKey, "")
	appendOpsUpstreamError(c, OpsUpstreamErrorEvent{
		Platform: account.Platform, AccountID: account.ID, AccountName: account.Name,
		UpstreamStatusCode: resp.StatusCode, UpstreamRequestID: resp.Header.Get("x-request-id"),
		Kind: "siwc_eligibility", Message: siwcNotEligibleCode,
	})
	if messages {
		writeAnthropicError(c, http.StatusBadGateway, siwcNotEligibleCode, siwcNotEligibleMessage)
	} else {
		writeOpenAIResponsesErrorJSON(c, http.StatusBadGateway, gin.H{"error": gin.H{
			"type": "upstream_error", "code": siwcNotEligibleCode, "message": siwcNotEligibleMessage,
		}})
	}
	return errors.New("SIWC eligibility rejected: " + siwcNotEligibleCode)
}
