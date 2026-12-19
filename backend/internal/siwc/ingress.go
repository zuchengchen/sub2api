package siwc

import (
	"net/http"

	"github.com/Wei-Shaw/sub2api/internal/pkg/response"
	"github.com/gin-gonic/gin"
)

const privateAccountHeader = "X-Sub2API-SIWC-Account"

// GatewayMiddlewares insert the connected app's explicit SIWC selection
// ahead of public API key auth and routing. The selected request is handled
// only as the owner's private request, even when SIWC cannot serve it.
func (h *Handler) GatewayMiddlewares(adminAuth, compliance gin.HandlerFunc) []gin.HandlerFunc {
	return []gin.HandlerFunc{
		func(c *gin.Context) {
			selection := c.Request.Header.Values(privateAccountHeader)
			if len(selection) == 0 {
				return
			}
			format, ok := privateGatewayFormat(c.Request.Method, c.FullPath())
			if h == nil || len(selection) != 1 || selection[0] == "" || !ok ||
				!localRequest(c.Request) || c.GetHeader("X-Admin-UI-Request") != "1" {
				response.NotFound(c, "SIWC is unavailable")
				c.Abort()
				return
			}
			c.Set("siwc_private_format", format)
			adminAuth(c)
		},
		func(c *gin.Context) {
			if _, selected := c.Get("siwc_private_format"); selected {
				compliance(c)
			}
		},
		func(c *gin.Context) {
			format, selected := c.Get("siwc_private_format")
			if !selected {
				return
			}
			c.Abort()
			c.AddParam("id", c.GetHeader(privateAccountHeader))
			h.withAccount(h.forward(format.(Format)))(c)
		},
	}
}

func privateGatewayFormat(method, path string) (Format, bool) {
	if method != http.MethodPost {
		return 0, false
	}
	switch path {
	case "/v1/responses":
		return Responses, true
	case "/v1/chat/completions":
		return ChatCompletions, true
	case "/v1/messages":
		return Messages, true
	default:
		return 0, false
	}
}
