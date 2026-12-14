//go:build unit

package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

type moderationAccountDirTestRepo struct {
	contentModerationTestRepo
	accounts   []ContentModerationExcludedAccount
	lastFilter ContentModerationAccountSearchFilter
}

func (r *moderationAccountDirTestRepo) SearchModerationAccounts(
	_ context.Context,
	filter ContentModerationAccountSearchFilter,
) ([]ContentModerationExcludedAccount, error) {
	r.lastFilter = filter
	var out []ContentModerationExcludedAccount
	for _, acc := range r.accounts {
		out = append(out, acc)
	}
	return out, nil
}

func (r *moderationAccountDirTestRepo) ListModerationAccountsByIDs(
	_ context.Context,
	ids []int64,
) ([]ContentModerationExcludedAccount, error) {
	byID := make(map[int64]ContentModerationExcludedAccount, len(r.accounts))
	for _, acc := range r.accounts {
		byID[acc.ID] = acc
	}
	out := make([]ContentModerationExcludedAccount, 0, len(ids))
	for _, id := range ids {
		if acc, ok := byID[id]; ok {
			out = append(out, acc)
		}
	}
	return out, nil
}

func TestContentModeration_ExcludedAccountSkipsAllStagesWithZeroSideEffects(t *testing.T) {
	ctx := context.Background()
	cfg := defaultContentModerationConfig()
	cfg.Enabled = true
	cfg.Mode = ContentModerationModePreBlock
	cfg.KeywordBlockingMode = ContentModerationKeywordModeKeywordOnly
	cfg.FirstLayerStage = ContentModerationFirstLayerStageEnforce
	cfg.HardBlockPatterns = []string{"blocked"}
	cfg.ExcludedAccountIDs = []int64{101, 202}
	cfg.AllGroups = true
	rawCfg, err := json.Marshal(cfg)
	require.NoError(t, err)

	repo := &moderationAccountDirTestRepo{
		accounts: []ContentModerationExcludedAccount{
			{ID: 101, Name: "Claude-OAuth-Pool-1", Platform: "anthropic", Type: "oauth"},
			{ID: 202, Name: "OpenAI-Key-VIP", Platform: "openai", Type: "apikey"},
		},
	}
	hashCache := &contentModerationTestHashCache{}
	settingRepo := &contentModerationTestSettingRepo{values: map[string]string{
		SettingKeyRiskControlEnabled:      "true",
		SettingKeyContentModerationConfig: string(rawCfg),
	}}
	svc := NewContentModerationService(settingRepo, repo, hashCache, nil, nil, nil, nil, nil)
	t.Cleanup(svc.Stop)

	input := runtimeCacheTestInput("blocked")
	require.True(t, svc.ShouldDeferForAccountExclusion(ctx, input))
	input.AccountID = 101
	require.False(t, svc.ShouldDeferForAccountExclusion(ctx, input))
	require.True(t, svc.IsAccountExcluded(ctx, input.AccountID))

	decision, err := svc.Check(ctx, input)
	require.NoError(t, err)
	require.True(t, decision.Allowed)
	require.False(t, decision.Blocked)
	require.False(t, decision.Flagged)
	require.Empty(t, hashCache.snapshotRecorded())
	require.Empty(t, repo.snapshotLogs())
	require.Zero(t, svc.preBlockChecked.Load())
	require.Zero(t, svc.secondLayerShadowSubmitted.Load())

	// Account exclusions apply to local review. Retain evidence of refusals
	// reported by the upstream independently.
	svc.RecordImageSafetyEvent(ctx, ImageSafetyRecordInput{
		UserID: 88, Model: "gpt-image-1", Prompt: "unsafe image", UpstreamStatus: 400,
	})
	svc.RecordCyberPolicyEvent(ctx, CyberPolicyRecordInput{
		UserID: 88, Model: "gpt-5.4", UpstreamMessage: "cyber policy violation",
	})
	require.Len(t, repo.snapshotLogs(), 2)

	input.AccountID = 303
	require.False(t, svc.IsAccountExcluded(ctx, input.AccountID))
	decision, err = svc.Check(ctx, input)
	require.NoError(t, err)
	require.True(t, decision.Blocked)

	updatedIDs := []int64{101, 202, 303, 303, 0, -1}
	view, err := svc.UpdateConfig(ctx, UpdateContentModerationConfigInput{ExcludedAccountIDs: &updatedIDs})
	require.NoError(t, err)
	require.Equal(t, []int64{101, 202, 303}, view.ExcludedAccountIDs)
	require.Len(t, view.ExcludedAccounts, 3)
	require.Equal(t, "Claude-OAuth-Pool-1", view.ExcludedAccounts[0].Name)
	require.Equal(t, "#303", view.ExcludedAccounts[2].Name)
	require.True(t, svc.IsAccountExcluded(ctx, input.AccountID))
	decision, err = svc.Check(ctx, input)
	require.NoError(t, err)
	require.True(t, decision.Allowed)
	require.False(t, decision.Blocked)

	updatedIDs = nil
	view, err = svc.UpdateConfig(ctx, UpdateContentModerationConfigInput{ExcludedAccountIDs: &updatedIDs})
	require.NoError(t, err)
	require.Empty(t, view.ExcludedAccounts)
	require.False(t, svc.IsAccountExcluded(ctx, input.AccountID))
	input.AccountID = 0
	require.False(t, svc.ShouldDeferForAccountExclusion(ctx, input))
}

func TestContentModerationAccountExclusionUsesOriginalScope(t *testing.T) {
	ctx := context.Background()
	settings := &contentModerationRuntimeSettingRepo{values: map[string]string{
		SettingKeyRiskControlEnabled:      "true",
		SettingKeyContentModerationConfig: `{"enabled":true,"mode":"pre_block","all_groups":false,"group_ids":[4],"model_filter":{"type":"include","models":["risk-cache-test"]},"excluded_account_ids":[8]}`,
	}}
	svc := NewContentModerationService(settings, &contentModerationTestRepo{}, nil, nil, nil, nil, nil, nil)
	t.Cleanup(svc.Stop)
	original, fallback := int64(4), int64(6)
	input := runtimeCacheTestInput("clean")
	input.Scope.GroupID = &original
	input.GroupID = &fallback
	input.Model = " RISK-CACHE-TEST "
	require.True(t, svc.ShouldDeferForAccountExclusion(ctx, input))
	input.Scope.InScope = false
	require.False(t, svc.ShouldDeferForAccountExclusion(ctx, input))
	input.Scope.InScope = true
	input.Scope.GroupID = &fallback
	require.False(t, svc.ShouldDeferForAccountExclusion(ctx, input))
	input.Scope.GroupID = &original
	input.Model = "other"
	require.False(t, svc.ShouldDeferForAccountExclusion(ctx, input))
	require.True(t, svc.IsAccountExcluded(ctx, 8))
	require.False(t, svc.IsAccountExcluded(ctx, 0))
	_, reads := settings.calls()
	require.Equal(t, 1, reads)
}

func TestZeroCopyModerationInputHash_MatchesLegacyEncoding(t *testing.T) {
	in := ContentModerationInput{
		Text:   "hello moderation",
		Images: []string{"data:image/png;base64,iVBORw0KGgo=", "https://example.com/a.png"},
	}
	legacy := sha256.New()
	_, _ = legacy.Write([]byte("text:" + in.Text))
	for _, img := range in.Images {
		sum := sha256.Sum256([]byte(img))
		_, _ = legacy.Write([]byte("\nimage:" + hex.EncodeToString(sum[:])))
	}
	want := hex.EncodeToString(legacy.Sum(nil))
	require.Equal(t, want, in.Hash())
}

func BenchmarkContentModerationExcludedAccount(b *testing.B) {
	cfg := defaultContentModerationConfig()
	cfg.Enabled = true
	cfg.ExcludedAccountIDs = []int64{101, 202, 303, 404}
	raw, err := json.Marshal(cfg)
	require.NoError(b, err)
	svc := NewContentModerationService(&contentModerationTestSettingRepo{values: map[string]string{
		SettingKeyRiskControlEnabled:      "true",
		SettingKeyContentModerationConfig: string(raw),
	}}, &contentModerationTestRepo{}, nil, nil, nil, nil, nil, nil)
	b.Cleanup(svc.Stop)
	_, err = svc.loadRuntimeSnapshot(context.Background())
	require.NoError(b, err)

	largeText := strings.Repeat("safe history turn ", 8*1024)
	input := runtimeCacheTestInput(largeText)
	input.AccountID = 202
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_, _ = svc.Check(context.Background(), input)
	}
}
