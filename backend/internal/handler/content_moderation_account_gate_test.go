//go:build unit

package handler

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	middleware2 "github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

const (
	moderationTestPrompt = `{"model":"gpt-5.5","input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"bad prompt"}]}]}`
	moderationTestSafe   = `{"model":"gpt-5.5","input":"safe"}`
)

type deferredModerationTestSuite struct {
	c        *gin.Context
	rec      *httptest.ResponseRecorder
	key      *service.APIKey
	subject  middleware2.AuthSubject
	svc      *service.ContentModerationService
	log      *zap.Logger
	observed *observer.ObservedLogs
}

func newDeferredModerationTestSuite(t *testing.T) *deferredModerationTestSuite {
	t.Helper()
	groupID := int64(7)
	rawCfg, err := json.Marshal(&service.ContentModerationConfig{
		Enabled:             true,
		Mode:                service.ContentModerationModePreBlock,
		GroupIDs:            []int64{groupID},
		ExcludedAccountIDs:  []int64{101},
		HardBlockPatterns:   []string{"bad prompt"},
		KeywordBlockingMode: service.ContentModerationKeywordModeKeywordOnly,
		FirstLayerStage:     service.ContentModerationFirstLayerStageEnforce,
		SecondLayerEnabled:  false,
		BlockStatus:         http.StatusForbidden,
		BlockMessage:        "内容审计测试阻断",
	})
	require.NoError(t, err)
	settings := &contentModerationHandlerSettingRepo{values: map[string]string{
		service.SettingKeyRiskControlEnabled:       "true",
		service.SettingKeyContentModerationConfig:  string(rawCfg),
		service.SettingKeyCyberPolicyUserAllowlist: "123",
	}}
	svc := service.NewContentModerationService(settings, &contentModerationHandlerTestRepo{}, nil, nil, nil, nil, nil, nil)
	t.Cleanup(svc.CloseContentModerationRuntime)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
	t.Cleanup(func() { releaseContentModerationReservation(c) })
	core, observed := observer.New(zap.InfoLevel)
	return &deferredModerationTestSuite{
		c: c, rec: rec, svc: svc, log: zap.New(core), observed: observed,
		key:     &service.APIKey{ID: 11, GroupID: &groupID, Group: &service.Group{ID: groupID, Platform: "openai"}},
		subject: middleware2.AuthSubject{UserID: 99},
	}
}

func (s *deferredModerationTestSuite) check(stage string, body []byte) *service.ContentModerationDecision {
	return runUnifiedContentModeration(s.c, s.log, s.svc, s.key, s.subject,
		service.ContentModerationProtocolOpenAIResponses, "gpt-5.5", body, stage)
}

func TestAccountModerationGate_ExcludedAccountSkipsAndFailoverEnforces(t *testing.T) {
	s := newDeferredModerationTestSuite(t)
	body := []byte(moderationTestPrompt)
	d := s.check("http", body)
	require.NotNil(t, d)
	require.True(t, d.Allowed)
	clear(body)
	require.Nil(t, s.check("http", []byte(moderationTestSafe)))
	h := &OpenAIGatewayHandler{}
	releases := 0
	release := func() { releases++ }
	require.False(t, rejectSelectedAccountIfModerated(s.c, 101, release, h.openAIContentModerationError))
	require.Zero(t, releases)
	require.Zero(t, s.observed.FilterMessage("content_moderation.gateway_check_start").Len())

	// The queue may replace an exempt account after admission.
	require.True(t, h.rejectModeratedAlternative(s.c, 202, release))
	require.Equal(t, 1, releases)
	require.Equal(t, http.StatusForbidden, s.rec.Code)
	require.Contains(t, s.rec.Body.String(), "content_policy_violation")
	input, ok := currentContentModerationInput(s.c)
	require.True(t, ok)
	require.Equal(t, int64(202), input.AccountID)
	require.Equal(t, moderationTestPrompt, string(input.Body))
	require.Equal(t, moderationTestPrompt, string(input.RawRequest.Body))
}

func TestAccountModerationGate_NonExcludedFailoverChecksOnce(t *testing.T) {
	s := newDeferredModerationTestSuite(t)
	require.True(t, s.check("http", []byte(moderationTestSafe)).Allowed)
	for _, id := range []int64{202, 203} {
		d := checkSelectedAccountModeration(s.c, id)
		require.NotNil(t, d)
		require.True(t, d.Allowed)
	}
	require.Equal(t, 1, s.observed.FilterMessage("content_moderation.gateway_check_start").Len())
}

func TestAccountModerationGate_AllowlistedUserPreservesLogOnly(t *testing.T) {
	s := newDeferredModerationTestSuite(t)
	s.subject.UserID = 123
	require.True(t, s.check("http", []byte(moderationTestPrompt)).Allowed)
	d := checkSelectedAccountModeration(s.c, 202)
	require.NotNil(t, d)
	require.True(t, d.Allowed)
	require.False(t, d.Blocked)
}

func TestAccountModerationGate_RejectsOverBudgetBeforeAccountSelection(t *testing.T) {
	s := newDeferredModerationTestSuite(t)
	s.svc.SetPendingRequestBodyBudgetForTest(1)
	d := s.check("http", []byte(moderationTestPrompt))
	require.NotNil(t, d)
	require.False(t, d.Allowed)
	require.Equal(t, http.StatusServiceUnavailable, d.StatusCode)
	require.Equal(t, service.ContentModerationActionBudgetRejected, d.Action)
	require.Zero(t, s.svc.PendingRequestBodyBytes())
}

func TestAccountModerationGate_WSSubsequentTurnRechecksNewOwner(t *testing.T) {
	s := newDeferredModerationTestSuite(t)
	s.c.Set(contentModerationWSTurnContextKey, 2)
	setOpsSelectedAccount(s.c, 101, "openai")
	require.True(t, s.check("subsequent_turn", []byte(moderationTestPrompt)).Allowed)
	setOpsSelectedAccount(s.c, 202, "openai")
	d := s.check("subsequent_turn", []byte(moderationTestPrompt))
	require.NotNil(t, d)
	require.True(t, d.Blocked)
}

func TestAccountModerationGate_WSRetryRebuildsPendingForCurrentTurn(t *testing.T) {
	s := newDeferredModerationTestSuite(t)
	s.c.Set(contentModerationWSTurnContextKey, 1)
	require.True(t, s.check("first_turn", []byte(moderationTestSafe)).Allowed)
	require.True(t, checkSelectedAccountModeration(s.c, 202).Allowed)
	s.c.Set(contentModerationWSTurnContextKey, 2)
	setOpsSelectedAccount(s.c, 101, "openai")
	require.True(t, s.check("subsequent_turn", []byte(moderationTestPrompt)).Allowed)
	require.Nil(t, resetWSRetryAccountModeration(s.c, s.log, s.svc, s.key, s.subject,
		service.ContentModerationProtocolOpenAIResponses, "gpt-5.5", []byte(moderationTestPrompt)))
	require.Equal(t, int64(len(moderationTestPrompt)), s.svc.PendingRequestBodyBytes())
	d := checkSelectedAccountModeration(s.c, 202)
	require.NotNil(t, d)
	require.True(t, d.Blocked)
	input, ok := currentContentModerationInput(s.c)
	require.True(t, ok)
	require.Equal(t, "subsequent_turn", input.RawRequest.Stage)
	require.Equal(t, moderationTestPrompt, string(input.RawRequest.Body))
}

func TestAccountModerationGate_AsyncRetainsBudgetUntilTaskCompletes(t *testing.T) {
	s := newDeferredModerationTestSuite(t)
	s.c.Request.URL.Path = "/v1/images/generations/async"
	body := []byte(moderationTestSafe)
	require.True(t, s.check("http", body).Allowed)
	task, _, cancel, err := newAsyncImageContext(s.c, body, time.Minute)
	require.NoError(t, err)
	defer cancel()
	releaseContentModerationReservation(s.c)
	require.Equal(t, int64(len(body)), s.svc.PendingRequestBodyBytes())
	require.True(t, checkSelectedAccountModeration(task, 202).Allowed)
	cancel()
	require.Zero(t, s.svc.PendingRequestBodyBytes())
}

func TestAccountModerationGate_StreamingCommittedEmitsSSE(t *testing.T) {
	for _, tc := range []struct{ path, protocol, event string }{
		{"/v1/responses", service.ContentModerationProtocolOpenAIResponses, "response.failed"},
		{"/v1/responses/compact", service.ContentModerationProtocolOpenAIResponses, "response.failed"},
		{"/v1/chat/completions", service.ContentModerationProtocolOpenAIChat, "error"},
		{"/v1/messages", service.ContentModerationProtocolAnthropicMessages, "error"},
	} {
		t.Run(tc.path, func(t *testing.T) {
			rec := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(rec)
			c.Request = httptest.NewRequest(http.MethodPost, tc.path, nil)
			c.Set(contentModerationInputContextKey, service.ContentModerationCheckInput{Protocol: tc.protocol})
			c.Header("Content-Type", "text/event-stream")
			_, err := c.Writer.WriteString(": ping\n\n")
			require.NoError(t, err)
			c.Writer.Flush()
			d := &service.ContentModerationDecision{Blocked: true, StatusCode: http.StatusForbidden, Message: "内容审计测试阻断"}
			require.True(t, writeDeferredModerationStreamError(c, d))
			payload, ok := strings.CutPrefix(rec.Body.String(), ": ping\n\nevent: "+tc.event+"\ndata: ")
			require.True(t, ok)
			require.True(t, json.Valid([]byte(payload)))
			require.Contains(t, payload, d.Message)
			if tc.protocol == service.ContentModerationProtocolAnthropicMessages {
				require.Contains(t, payload, `"type":"error"`)
			}
			streamErr, ok := service.GetOpsStreamError(c)
			require.True(t, ok)
			require.False(t, streamErr.NonStream)
			require.Equal(t, http.StatusForbidden, streamErr.IntendedStatus)
			require.Equal(t, "content_policy_violation", streamErr.Code)
		})
	}
}
