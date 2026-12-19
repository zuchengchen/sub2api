package service

import (
	"context"

	"github.com/gin-gonic/gin"
)

type openAIConnectionCapabilityContextKey struct{}

// WithOpenAIConnectionCapabilityForRequest records the inbound capability
// required by managed connection selection. Ordinary Responses scheduling
// uses the broader Chat Completions predicate to include Chat-only upstreams.
func WithOpenAIConnectionCapabilityForRequest(ctx context.Context, c *gin.Context) context.Context {
	if ctx == nil || c == nil || c.Request == nil || c.Request.URL == nil {
		return ctx
	}
	return context.WithValue(ctx, openAIConnectionCapabilityContextKey{}, connectionCapabilityForRequest(c))
}

func (a *Account) supportsOpenAIEndpointCapabilityForRequest(ctx context.Context, capability OpenAIEndpointCapability) bool {
	if ctx != nil && a.HasManagedOpenAIConnections() && a.AuthConnectionID == "" {
		switch capability {
		case OpenAIEndpointCapabilityChatCompletions, OpenAIEndpointCapabilityResponses:
			if required, ok := ctx.Value(openAIConnectionCapabilityContextKey{}).(string); ok {
				return a.managedConnectionSupports(required)
			}
		}
	}
	return a.SupportsOpenAIEndpointCapability(capability)
}
