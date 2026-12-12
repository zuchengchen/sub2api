package service

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
)

// A pooled socket may serve a later request after the account was edited.
// Retain only the fingerprint of the credentials and route used to dial it.
type openAIWSModelAttempt [sha256.Size]byte

// Text error frames can be normalized by the gateway or carry the same
// message verbatim. Only errors from the upstream side enter this check.
func openAIWSModelUnavailableFrame(eventType string, payload []byte) bool {
	return (eventType == "error" || eventType == "response.failed") &&
		(isOpenAIModelUnavailableError(http.StatusBadRequest, payload) || openAIErrorHasFixedModelMessage(http.StatusBadRequest, payload))
}

func openAIWSModelAttemptDigest(account *Account) openAIWSModelAttempt {
	data, err := json.Marshal([]any{account.ID, account.Platform, account.Type,
		account.Credentials, account.ProxyID, OpenAIModelUnavailableRoute(account)})
	if err != nil {
		return openAIWSModelAttempt{}
	}
	return sha256.Sum256(data)
}

func openAIWSModelAttemptForDial(selected, owner *Account, headers http.Header) openAIWSModelAttempt {
	if owner == nil {
		owner = selected
	}
	if !selected.IsOpenAICompatible() || !sameOpenAIModelAttemptRoute(selected, owner) || !openAIInferenceBearerMatches(owner, headers) {
		return openAIWSModelAttempt{}
	}
	return openAIWSModelAttemptDigest(owner)
}

func (attempt openAIWSModelAttempt) verified(conn openAIWSClientConn, err error) openAIWSModelAttempt {
	if native, ok := conn.(*coderOpenAIWSClientConn); ok && native.authAttemptChanged {
		return openAIWSModelAttempt{}
	}
	if !openAIWSDialAuthAttemptUnchanged(err) {
		return openAIWSModelAttempt{}
	}
	var handshakeErr *openAIWSHandshakeError
	if errors.As(err, &handshakeErr) && handshakeErr != nil && handshakeErr.modelBodyIncomplete {
		return openAIWSModelAttempt{}
	}
	return attempt
}

// A socket identifies the credential, while each outgoing turn identifies
// its own model. Never use a model echoed in an upstream error as the key.
func (s *OpenAIGatewayService) cooldownOpenAIWSModelUnavailable(ctx context.Context, selected *Account, attempt openAIWSModelAttempt, upstreamModel string) {
	if selected == nil || attempt == (openAIWSModelAttempt{}) || strings.TrimSpace(upstreamModel) == "" {
		return
	}
	repo := s.modelUnavailableAccountRepository()
	if repo == nil {
		return
	}
	account := snapshotOpenAIInferenceAttemptAccount(selected)
	if openAIWSModelAttemptDigest(account) != attempt {
		// A fresh handshake may have used a rotated token. A reused socket
		// can belong to the old token even when this request selected the new one.
		stateCtx, cancel := openAIAccountStateContext(ctx)
		defer cancel()
		current, err := repo.GetByID(stateCtx, selected.ID)
		if err != nil || !current.IsOpenAICompatible() || openAIWSModelAttemptDigest(current) != attempt {
			return
		}
		account = current
	}
	s.cooldownOpenAIModelUnavailable(ctx, account, upstreamModel)
}
