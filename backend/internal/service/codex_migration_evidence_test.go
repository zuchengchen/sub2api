//go:build unit

package service

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

type codexTestBindingObserver struct {
	groupID, owner int64
	primary, old   string
	err            error
}

func (o *codexTestBindingObserver) ObserveCodexBinding(_ context.Context, groupID int64, primary, old string, _ time.Duration) (int64, error) {
	o.groupID, o.primary, o.old = groupID, primary, old
	return o.owner, o.err
}

func TestCodexMigrationBindingMustPrecedeSelection(t *testing.T) {
	s, c, a := sourceTestHandshake(t)
	group := int64(7)
	key := getAPIKeyFromContext(c)
	key.GroupID = &group
	s.cfg.Gateway.OpenAIWS.SessionHashReadOldFallback = true
	hash, old := deriveOpenAISessionHashes(sourceTestSession)
	observer := &codexTestBindingObserver{owner: a.ID}
	s.captureCodexBinding(c, hash, nil, observer)
	require.Equal(t, group, observer.groupID)
	require.NotZero(t, key.ID)
	require.Equal(t, s.openAISessionCacheKey(hash), observer.primary)
	require.Equal(t, s.openAISessionCacheKey(old), observer.old)
	check := func(hash string, id int64, want bool) {
		ok, err := confirmedCodexBinding(c, hash, id)
		require.NoError(t, err)
		require.Equal(t, want, ok)
	}
	check(hash, a.ID, true)
	check(hash, a.ID+1, false)
	check("other", a.ID, false)
	key.ID++
	check(hash, a.ID, false)
	key.ID--
	group++
	check(hash, a.ID, false)
	group--
	observer.owner = 0
	s.captureCodexBinding(c, hash, nil, observer)
	check(hash, a.ID, false)
	observer.err = errors.New("synthetic failure")
	s.captureCodexBinding(c, hash, nil, observer)
	ok, err := confirmedCodexBinding(c, hash, a.ID)
	require.False(t, ok)
	require.ErrorIs(t, err, observer.err)
}

func TestCodexMigrationIgnoresAnonymousAndWeakSignals(t *testing.T) {
	s, c, _ := sourceTestHandshake(t)
	group := int64(7)
	getAPIKeyFromContext(c).GroupID = &group
	observer := &codexTestBindingObserver{}
	s.captureCodexBinding(c, "unrelated", nil, observer)
	require.Zero(t, observer.groupID)
	c.Request.Header.Del("session-id")
	c.Request.Header.Del("thread-id")
	c.Request.Header.Del(openAIWSTurnMetadataHeader)
	body := []byte(`{"prompt_cache_key":"shared","input":"same input"}`)
	s.captureCodexBinding(c, s.GenerateSessionHash(c, body), body, observer)
	require.Zero(t, observer.groupID)
	c.Request.Header.Set("session-id", sourceTestSession)
	getAPIKeyFromContext(c).User = nil
	s.captureCodexBinding(c, s.GenerateSessionHash(c, nil), nil, observer)
	require.Zero(t, observer.groupID)
}
