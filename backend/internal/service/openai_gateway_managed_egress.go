package service

import (
	"context"
	"errors"
	"net/http"
	"strings"
)

func (s *OpenAIGatewayService) doOpenAIManagedConnectionUpstream(
	request *http.Request,
	proxyURL string,
	account *Account,
	inference bool,
	canonicalModel string,
) (*http.Response, error) {
	if account.usesManagedBPS() {
		return nil, errors.New("Excel BPS authorization requires its own Responses transport")
	}
	if err := checkNativeReasoningRequestCredential(request); err != nil {
		return nil, err
	}
	ctx := request.Context()
	if inference || canonicalModel != "" {
		responses := request.URL != nil && strings.HasSuffix(strings.TrimRight(request.URL.Path, "/"), "/responses")
		if err := checkOpenAIModelRetry(ctx, canonicalModel, responses); err != nil {
			return nil, err
		}
		if err := beginOpenAIRecoverySend(ctx); err != nil {
			return nil, err
		}
	}
	request = request.WithContext(WithHTTPUpstreamRedirectsDisabled(ctx))
	if err := s.fenceAuthConnectionEgress(request.Context(), request, account); err != nil {
		return nil, err
	}
	return s.httpUpstream.Do(request, proxyURL, account.ID, account.Concurrency)
}

// Probes and native WebSocket use a transport outside the managed HTTP sender.
// Recheck the durable policy so a cached legacy account cannot bypass routing.
func (s *OpenAIGatewayService) validateLegacyOpenAITransport(ctx context.Context, account *Account) error {
	if account == nil || account.Platform != PlatformOpenAI {
		return nil
	}
	if account.HasManagedOpenAIConnections() || account.AuthConnectionID != "" {
		return errors.New("authorization is unavailable for legacy OpenAI transport")
	}
	if s != nil && s.excelOAuthReauth != nil {
		return s.excelOAuthReauth.validateAuthConnectionPolicy(ctx, account)
	}
	return nil
}
