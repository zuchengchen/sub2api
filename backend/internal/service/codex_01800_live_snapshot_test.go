package service

import (
	"net/http"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/codextransport"
	"github.com/Wei-Shaw/sub2api/internal/pkg/codexwire"
	"github.com/stretchr/testify/require"
)

func TestCodex01800LiveSnapshotIdentityScope(t *testing.T) {
	for _, version := range []string{"0.166.0", "0.177.3", "0.180.0"} {
		t.Run(version, func(t *testing.T) {
			svc, record := liveTransportTestService(t, true)
			account := svc.accountRepo.(*liveTestAccountRepo).account
			record.GroupID = 5
			record.ExpiresAt = time.Now().Add(time.Hour)
			saved := http.Header{
				"User-Agent": {"codex_exec/" + version + " (Linux; x86_64) terminal (codex_exec; " + version + ")"},
				"Version":    {version}, "Originator": {"codex_exec"},
				"Authorization": {"Bearer synthetic"}, "X-Oai-Attestation": {"synthetic"},
				"Session-Id": {"synthetic-session"}, "Thread-Id": {"synthetic-thread"},
			}
			var err error
			record.UpstreamContextCiphertext, err = svc.encryptLiveUpstreamContext(account.ID, record.CallID, saved)
			require.NoError(t, err)
			store := &liveTestStore{}
			svc.cache = store
			ctx := t.Context()
			require.NoError(t, store.SaveLiveCall(ctx, record, time.Hour))
			owner := LiveCallIdentity{APIKeyID: record.APIKeyID, UserID: record.UserID, GroupID: liveOptionalID(record.GroupID)}
			// A user-supplied persona has no authority over this mapping.
			owner.UserAgent = "codex_exec/0.1.0"
			loaded, err := svc.GetLiveCallForIdentity(ctx, record.CallID, owner)
			require.NoError(t, err)
			h, err := svc.liveSidebandHeaders(ctx, account, loaded)
			require.NoError(t, err)
			for key := range saved {
				require.Equal(t, saved.Values(key), h.Values(key), key)
			}
			require.Equal(t, saved.Get("Session-Id"), h.Get("X-Session-Id"))

			for _, change := range []func(*LiveCallIdentity){
				func(i *LiveCallIdentity) { i.UserID++ },
				func(i *LiveCallIdentity) { i.APIKeyID++ },
				func(i *LiveCallIdentity) { i.GroupID = liveOptionalID(record.GroupID + 1) },
			} {
				other := owner
				change(&other)
				_, err = svc.GetLiveCallForIdentity(ctx, record.CallID, other)
				require.ErrorIs(t, err, ErrLiveIdentityMismatch)
			}
			_, err = svc.GetLiveCallForIdentity(ctx, "another-call", owner)
			require.ErrorIs(t, err, ErrLiveCallNotFound)
			other := *loaded
			other.CallID = "another-call"
			other.CallHash = hashLiveCallID(other.CallID)
			_, err = svc.liveSidebandHeaders(ctx, account, &other)
			require.ErrorIs(t, err, ErrLiveIdentityMismatch)
			other = *loaded
			other.AccountID++
			_, err = svc.liveSidebandHeaders(ctx, account, &other)
			require.ErrorIs(t, err, ErrLiveIdentityMismatch)
			other = *loaded
			other.UpstreamContextCiphertext = "not-a-saved-context"
			_, err = svc.liveSidebandHeaders(ctx, account, &other)
			require.Error(t, err)

			// The generic IPC guard must always pin untrusted, matching-looking
			// headers, including those carrying session and attestation fields.
			ordinary := http.Header{}
			for _, kv := range CodexTransportHeaders(codexwire.OrderCodexLiveWSHeaders(saved.Clone())) {
				ordinary.Add(kv[0], kv[1])
			}
			require.Equal(t, codextransport.Version, ordinary.Get("Version"))
			require.Contains(t, ordinary.Get("User-Agent"), "/"+codextransport.Version+" ")
			require.Equal(t, saved.Get("Session-Id"), ordinary.Get("Session-Id"))
			record.Controller = LiveControllerClosed
			require.NoError(t, store.SaveLiveCall(ctx, record, time.Hour))
			_, err = svc.GetLiveCallForIdentity(ctx, record.CallID, owner)
			require.ErrorIs(t, err, ErrLiveCallNotFound)
		})
	}
}
