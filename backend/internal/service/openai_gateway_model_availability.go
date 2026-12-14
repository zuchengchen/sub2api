package service

import (
	"context"
	"strings"
	"time"
)

// DiagnoseModelAvailabilityForPlatform reports whether the requested model
// is configured to be served by any persistently eligible OpenAI-compatible
// account in the group for the given platform (e.g. PlatformOpenAI,
// PlatformGrok). The platform scopes the candidate pool so distinct
// OpenAI-compatible platforms do not cross-contaminate diagnosis results.
// The query bypasses scheduler snapshots and ignores transient runtime state.
//
// Safe to call on the error path: returns {true,true} on any internal
// failure or when the inputs preclude meaningful diagnosis (empty model,
// nil service), so callers stay on the 503 fallback branch.
func (s *OpenAIGatewayService) DiagnoseModelAvailabilityForPlatform(
	ctx context.Context,
	groupID *int64,
	requestedModel string,
	platform string,
) ModelAvailabilityDiagnosis {
	return s.diagnoseOpenAIModelAvailability(ctx, groupID, requestedModel, platform, false)
}

func (s *OpenAIGatewayService) DiagnoseCompactModelAvailabilityForPlatform(ctx context.Context, groupID *int64, requestedModel, platform string) ModelAvailabilityDiagnosis {
	return s.diagnoseOpenAIModelAvailability(ctx, groupID, requestedModel, platform, true)
}

func (s *OpenAIGatewayService) diagnoseOpenAIModelAvailability(ctx context.Context, groupID *int64, requestedModel, platform string, requireCompact bool) ModelAvailabilityDiagnosis {
	if s == nil {
		return ModelAvailabilityDiagnosis{HasAccountsInPool: true, HasModelSupport: true}
	}
	requestedModel = strings.TrimSpace(requestedModel)
	if requestedModel == "" {
		return ModelAvailabilityDiagnosis{HasAccountsInPool: true, HasModelSupport: true}
	}
	if s.accountRepo == nil {
		return ModelAvailabilityDiagnosis{HasAccountsInPool: true, HasModelSupport: true}
	}

	poolActive := openAICompositePoolActive(ctx)
	var platforms []string
	cachePlatform := NormalizeOpenAICompatiblePlatform(platform)
	if poolActive {
		platforms = activeCompositePoolPlatformsForDiagnosis(ctx)
		if len(platforms) == 0 {
			return ModelAvailabilityDiagnosis{HasAccountsInPool: true, HasModelSupport: true}
		}
		cachePlatform = "pool:" + strings.Join(platforms, ",")
	} else {
		platforms = []string{cachePlatform}
	}

	queryGroupID := groupID
	includeGrouped := false
	if s.cfg.UsesSharedSimpleModePool() {
		queryGroupID = nil
		includeGrouped = true
	}
	key := modelAvailabilityDiagnosisCacheKey{
		platform:   cachePlatform,
		model:      requestedModel,
		noGroup:    queryGroupID == nil,
		grouped:    includeGrouped,
		contextKey: modelAvailabilityDiagnosisContextKey(ctx),
	}
	if queryGroupID != nil {
		key.groupID = *queryGroupID
	}
	return s.modelAvailabilityDiagCache.getOrLoad(key, func() (ModelAvailabilityDiagnosis, bool) {
		accounts, err := s.accountRepo.ListModelAvailabilityCandidates(
			ctx,
			queryGroupID,
			platforms,
			includeGrouped,
		)
		if err != nil {
			// Conservative fallback so the caller keeps returning 503; we do
			// not want a transient lookup failure to flip into 404
			// model_not_found. Do not cache the failure: the next request
			// retries.
			return ModelAvailabilityDiagnosis{HasAccountsInPool: true, HasModelSupport: true}, false
		}

		diag := ModelAvailabilityDiagnosis{}
		var earliestRecovery time.Duration
		hasUncooledCandidate := false
		for i := range accounts {
			diag.HasAccountsInPool = true
			// Keep compatible providers' existing capacity diagnostics unchanged.
			// Only GPT image names use the Codex-specific model support fence.
			if OpenAIImagesEndpointFromContext(ctx) && platform == PlatformOpenAI && isOpenAIImageGenerationModel(requestedModel) &&
				!accountSupportsOpenAICapabilities(ctx, &accounts[i], "", OpenAIImagesCapabilityBasic, requestedModel) {
				continue
			}
			target := resolveOpenAIAccountUpstreamModelForRequest(&accounts[i], requestedModel, requireCompact)
			if accounts[i].RejectsOpenAICodexModel(target) {
				diag.UnsupportedCodexModel = target
				continue
			}
			if isRetiredOpenAISubscriptionModel(&accounts[i], target) {
				diag.HasRetiredSubscriptionModel = true
			}
			// Mirrors the per-candidate filter used during account selection
			// (openai_account_scheduler.isAccountRequestCompatible): empty
			// model_mapping accepts everything; otherwise the explicit / wildcard
			// mapping must match.
			supported := supportsOpenAIRequestModel(&accounts[i], requestedModel, requireCompact)
			if poolActive {
				supported = openAISchedulingModelSupported(ctx, &accounts[i], requestedModel, requireCompact)
			}
			if supported {
				diag.HasModelSupport = true
				if remaining := accountCooldownRemaining(ctx, &accounts[i], requestedModel); remaining > 0 {
					if earliestRecovery == 0 || remaining < earliestRecovery {
						earliestRecovery = remaining
					}
				} else {
					hasUncooledCandidate = true
				}
			}
		}
		if hasUncooledCandidate {
			earliestRecovery = 0
		}
		diag.RetryAfterSeconds = ceilRetryAfterSeconds(earliestRecovery, DownstreamRetryAfterMaxSeconds(s.cfg))
		return diag, true
	})
}
