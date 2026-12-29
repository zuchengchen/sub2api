package service

import (
	"context"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/codextransport"
	"github.com/gin-gonic/gin"
)

// Optional, private to Redis-backed deployments. A normal scheduler sticky
// hit alone cannot distinguish a legacy binding from another request's write.
type codexBindingObserver interface {
	ObserveCodexBinding(context.Context, int64, string, string, time.Duration) (int64, error)
}

type codexBindingEvidence struct {
	groupID, keyID, owner int64
	hash                  string
	err                   error
}

const codexBindingKey = "codex_original_binding"

// CaptureCodexSessionBinding runs once before the first selection can write
// account affinity. It never selects an account or creates a transport pin.
func (s *OpenAIGatewayService) CaptureCodexSessionBinding(c *gin.Context, platform, hash string, body []byte) {
	if s == nil || platform != PlatformOpenAI || hash == "" || !codextransport.SessionStoreEnabled() {
		return
	}
	if observer, ok := s.cache.(codexBindingObserver); ok {
		s.captureCodexBinding(c, hash, body, observer)
	}
}

func (s *OpenAIGatewayService) captureCodexBinding(c *gin.Context, hash string, body []byte, observer codexBindingObserver) {
	if c == nil || c.Request == nil {
		return
	}
	key := getAPIKeyFromContext(c)
	if key == nil || key.ID <= 0 || key.UserID <= 0 || key.User == nil || key.User.ID != key.UserID || key.GroupID == nil {
		return
	}
	_, seed := codexIngressSession(c, key, body)
	if seed == "" {
		return
	}
	primary, old := deriveOpenAISessionHashes(seed)
	if primary != hash {
		return
	}
	if !s.openAISessionHashReadOldFallbackEnabled() {
		old = ""
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), codextransport.SessionRouteTimeout)
	defer cancel()
	owner, err := observer.ObserveCodexBinding(ctx, *key.GroupID, s.openAISessionCacheKey(primary), s.openAISessionCacheKey(old), s.openAIWSSessionStickyTTL())
	c.Set(codexBindingKey, codexBindingEvidence{groupID: *key.GroupID, keyID: key.ID, owner: owner, hash: hash, err: err})
}

func confirmedCodexBinding(c *gin.Context, hash string, account int64) (bool, error) {
	raw, _ := c.Get(codexBindingKey)
	proof, ok := raw.(codexBindingEvidence)
	key := getAPIKeyFromContext(c)
	if !ok || key == nil || key.GroupID == nil || *key.GroupID != proof.groupID || key.ID != proof.keyID || proof.hash != hash {
		return false, nil
	}
	return account > 0 && proof.owner == account && proof.err == nil, proof.err
}
