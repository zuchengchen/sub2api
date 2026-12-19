package service

import "context"

func (s *OpenAIOAuthReauthService) AcquireOpenAISIWCGatewayGrant(ctx context.Context, account *Account) (OpenAISIWCGatewayGrant, error) {
	var result OpenAISIWCGatewayGrant
	if !account.IsSIWCEnabled() {
		return result, errOpenAISIWCGrantUnavailable
	}
	if err := s.validateAuthConnectionPolicy(ctx, account); err != nil {
		return result, err
	}
	fresh, err := s.accountFor(ctx, account.ID)
	if err != nil {
		return result, err
	}
	proxy, err := s.siwcInferenceProxy(ctx, fresh)
	if err != nil {
		return result, err
	}
	result.ProxyURL = proxy
	if account.AuthConnectionID != "" {
		// Selection has already refreshed and projected this connection.
		result.AccessToken = account.GetCredential("access_token")
	} else {
		if !fresh.IsSIWCEnabled() {
			return result, errOpenAISIWCGrantUnavailable
		}
		result.AccessToken, err = s.SIWCAccessToken(ctx, fresh, s.siwcTokenCache)
		if err != nil {
			return result, err
		}
	}
	token := result.AccessToken
	result.ValidateBeforeSend = func(sendCtx context.Context) error {
		if err := s.validateAuthConnectionPolicy(sendCtx, account); err != nil {
			return err
		}
		current, err := s.accountFor(sendCtx, account.ID)
		if err != nil {
			return err
		}
		currentProxy, err := s.siwcInferenceProxy(sendCtx, current)
		if err != nil {
			return err
		}
		if currentProxy != proxy {
			return errOpenAIRequestProxyUnavailable
		}
		if account.AuthConnectionID != "" {
			return s.ValidateAuthConnectionSend(sendCtx, account)
		}
		_, grant, err := s.readSIWCGrant(sendCtx, account.ID)
		if err != nil {
			return err
		}
		if !current.IsSIWCEnabled() || grant == nil || grant.AccessToken != token {
			return errOpenAISIWCGrantUnavailable
		}
		return validateSIWCGrant(current, grant)
	}
	result.Rejected = func(sendCtx context.Context) {
		s.rejectSIWCAccessToken(sendCtx, account, token, s.siwcTokenCache)
	}
	return result, nil
}

func (s *OpenAIOAuthReauthService) siwcInferenceProxy(ctx context.Context, account *Account) (string, error) {
	_, hasRoute := openAIRequestProxyFromContext(ctx, account.ID)
	if account.OpenAIRequestProxyEnabled() || hasRoute {
		if !hasRoute {
			return "", errOpenAIRequestProxyUnavailable
		}
		return resolveOpenAIMaintenanceProxy(ctx, account, s.oauth.proxyRepo)
	}
	return s.reauthProxyURL(ctx, account.ProxyID)
}
