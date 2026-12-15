//go:build unit

package handler

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/ctxkey"
	"github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

type embeddingsRecoverySlots struct {
	*limitedKeySlotTestCache
	onFirstRelease func()
}

func (s *embeddingsRecoverySlots) ReleaseAccountSlot(ctx context.Context, id int64, request string) error {
	err := s.limitedKeySlotTestCache.ReleaseAccountSlot(ctx, id, request)
	if hook := s.onFirstRelease; hook != nil {
		s.onFirstRelease = nil
		hook()
	}
	return err
}

func (s *embeddingsRecoverySlots) checkReleased(t *testing.T, accounts int) {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	require.Equal(t, accounts, s.accountAcquireCalls)
	require.Equal(t, accounts, s.accountReleaseCalls)
	require.Equal(t, 1, s.userAcquireCalls)
	require.Equal(t, 1, s.userReleaseCalls)
	require.Equal(t, []int{1}, s.limits)
	require.Equal(t, 1, s.apiKeyReleaseCalls)
	require.Zero(t, s.apiKeyTrackCalls)
	require.False(t, s.invalidRelease)
	require.Empty(t, s.active)
}

type embeddingsRecoveryUpstream struct {
	service.HTTPUpstream
	replies  []*http.Response
	ids      []int64
	attempts []int
	sent     []time.Time
	models   []string
}

func (u *embeddingsRecoveryUpstream) Do(req *http.Request, _ string, id int64, _ int) (*http.Response, error) {
	u.ids = append(u.ids, id)
	u.attempts = append(u.attempts, service.OpenAIRecoveryAttempt(req.Context()))
	u.sent = append(u.sent, time.Now())
	body, err := io.ReadAll(req.Body)
	_ = req.Body.Close()
	if err != nil {
		return nil, err
	}
	u.models = append(u.models, gjson.GetBytes(body, "model").String())
	if len(u.replies) == 0 {
		return nil, io.ErrUnexpectedEOF
	}
	resp := u.replies[0]
	u.replies = u.replies[1:]
	return resp, nil
}

func embeddingsReply(status int, body string) *http.Response {
	return &http.Response{
		StatusCode: status, Header: http.Header{"Content-Type": {"application/json"}},
		Body: io.NopCloser(strings.NewReader(body)),
	}
}

func embeddingsSuccess() *http.Response {
	return embeddingsReply(http.StatusOK, `{"object":"list","data":[{"index":0,"object":"embedding","embedding":[0.25]}],"usage":{"prompt_tokens":4,"total_tokens":4}}`)
}

const embeddingsRecoveryModel = "text-embedding-3-large"

type embeddingsRecoveryFixture struct {
	h        *OpenAIGatewayHandler
	c        *gin.Context
	rec      *httptest.ResponseRecorder
	slots    *embeddingsRecoverySlots
	upstream *embeddingsRecoveryUpstream
	usage    *openAIWSUsageHandlerUsageLogRepoStub
	route    overloadRoute
	accounts []service.Account
}

func newEmbeddingsRecoveryFixture(t *testing.T, replies ...*http.Response) *embeddingsRecoveryFixture {
	t.Helper()
	gin.SetMode(gin.TestMode)
	cfg := &config.Config{RunMode: config.RunModeSimple}
	slots := &embeddingsRecoverySlots{limitedKeySlotTestCache: &limitedKeySlotTestCache{
		helperConcurrencyCacheStub: &helperConcurrencyCacheStub{
			userSeq: []bool{true}, accountSeq: []bool{true, true, true, true, true, true},
		},
	}}
	concurrency := service.NewConcurrencyService(slots)
	repo := &openAIWSFailoverHandlerAccountRepoStub{}
	group := &service.Group{ID: 42, Platform: service.PlatformOpenAI}
	for i := int64(1); i <= 4; i++ {
		a := newPinnedCodexAccount(i, service.StatusActive, true, false)
		a.GroupIDs = []int64{group.ID}
		a.Extra = map[string]any{"openai_passthrough": true}
		a.Credentials["model_mapping"] = map[string]any{"text-embedding-3-small": embeddingsRecoveryModel}
		a.Credentials["pool_mode"] = true
		a.Credentials["pool_mode_retry_status_codes"] = []any{429, 503}
		repo.accounts = append(repo.accounts, a)
	}
	upstream := &embeddingsRecoveryUpstream{replies: replies}
	usage := &openAIWSUsageHandlerUsageLogRepoStub{created: make(chan *service.UsageLog, 4)}
	billing := service.NewBillingCacheService(nil, nil, nil, nil, nil, nil, cfg, nil)
	t.Cleanup(billing.Stop)
	gateway := service.NewOpenAIGatewayService(repo, usage, nil, nil, nil, nil, nil, cfg,
		nil, concurrency, service.NewBillingService(cfg, nil), service.NewRateLimitService(repo, nil, cfg, nil), billing, upstream,
		&service.DeferredService{}, nil, nil, nil, nil, nil, nil, nil)
	h := NewOpenAIGatewayHandler(gateway, concurrency, billing, &service.APIKeyService{}, nil, nil, nil, nil, cfg)
	h.maxAccountSwitches = 10
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/embeddings",
		strings.NewReader(`{"model":"text-embedding-3-small","input":"synthetic"}`))
	c.Set(string(middleware.ContextKeyAPIKey), &service.APIKey{ID: 7, UserID: 2, Concurrency: 1, GroupID: &group.ID, Group: group, User: &service.User{ID: 2}})
	c.Set(string(middleware.ContextKeyUser), middleware.AuthSubject{UserID: 2, Concurrency: 2})
	return &embeddingsRecoveryFixture{h: h, c: c, rec: rec, slots: slots, upstream: upstream, usage: usage,
		route: overloadRoute{group.ID, embeddingsRecoveryModel, "embeddings"}, accounts: repo.accounts}
}

func TestOpenAIEmbeddingsRecoveryBudget(t *testing.T) {
	limited := func(delay string) *http.Response {
		r := embeddingsReply(http.StatusTooManyRequests, `{"error":{"message":"rate limited"}}`)
		if delay != "" {
			r.Header.Set("Retry-After-Ms", delay)
		}
		return r
	}
	overload := func() *http.Response { return capacityShedHTTPOverloadResponse("") }
	quota := embeddingsReply(http.StatusTooManyRequests, `{"error":{"code":"usage_limit_reached","resets_in_seconds":600}}`)
	quota.Header.Set("Retry-After", "60")
	for _, tc := range []struct {
		name     string
		replies  []*http.Response
		status   int
		attempts []int
		hint     string
		wait     time.Duration
	}{
		{"temp 429 then recovery", []*http.Response{limited("20"), embeddingsSuccess()}, 200, []int{1, 2}, "", 20 * time.Millisecond},
		{"temp 429 at limit", []*http.Response{limited(""), limited(""), limited(""), embeddingsSuccess()}, 429, []int{1, 2, 3}, "", 0},
		{"overload at limit", []*http.Response{overload(), overload(), overload(), embeddingsSuccess()}, 503, []int{1, 2, 3}, "", 0},
		{"mixed at limit", []*http.Response{limited(""), overload(), limited(""), embeddingsSuccess()}, 429, []int{1, 2, 3}, "", 0},
		{"long 429", []*http.Response{limited("60000"), embeddingsSuccess()}, 429, []int{1}, "60", 0},
		{"long overload", []*http.Response{capacityShedHTTPOverloadResponse("60000"), embeddingsSuccess()}, 503, []int{1}, "60", 0},
		{"account quota may switch", []*http.Response{quota, embeddingsSuccess()}, 200, []int{1, 2}, "", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newEmbeddingsRecoveryFixture(t, tc.replies...)
			f.h.Embeddings(f.c)
			require.Equal(t, tc.status, f.rec.Code)
			require.Equal(t, tc.attempts, f.upstream.attempts)
			seen := map[int64]bool{}
			for i, id := range f.upstream.ids {
				require.False(t, seen[id], "embeddings must not retry the same account")
				seen[id] = true
				require.Equal(t, embeddingsRecoveryModel, f.upstream.models[i])
			}
			if tc.wait > 0 {
				require.GreaterOrEqual(t, f.upstream.sent[1].Sub(f.upstream.sent[0]), tc.wait)
			}
			if tc.hint != "" {
				require.Equal(t, tc.hint, f.rec.Header().Get("Retry-After"))
			}
			f.slots.checkReleased(t, len(tc.attempts))
			if tc.status == 200 {
				require.Len(t, f.usage.created, 1)
				log := <-f.usage.created
				require.Equal(t, f.upstream.ids[len(f.upstream.ids)-1], log.AccountID)
				require.Equal(t, 4, log.InputTokens)
			} else {
				require.Empty(t, f.usage.created)
			}
			if tc.status == 503 {
				require.Contains(t, f.h.pressure.lanes, f.route)
				require.Contains(t, f.rec.Body.String(), "overloaded")
			}
		})
	}
}

func TestOpenAIEmbeddingsRecoveryQueueReleasesAccount(t *testing.T) {
	for _, cancelWhileQueued := range []bool{false, true} {
		name := "resume"
		if cancelWhileQueued {
			name = "cancel"
		}
		t.Run(name, func(t *testing.T) {
			f := newEmbeddingsRecoveryFixture(t, embeddingsSuccess())
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			f.c.Request = f.c.Request.WithContext(ctx)
			gate := &f.h.pressure
			for i := range 4 {
				gate.observe(f.route, &f.accounts[i], true, false)
			}
			lane := gate.lanes[f.route]
			require.NotNil(t, lane)
			require.True(t, lane.until.After(time.Now()))
			lane.next = lane.until
			checked := false
			f.slots.onFirstRelease = func() {
				require.Equal(t, 1, lane.count)
				require.Empty(t, f.upstream.ids)
				require.Equal(t, f.slots.accountAcquireCalls, f.slots.accountReleaseCalls)
				require.Len(t, f.slots.active, 1)
				require.Zero(t, f.slots.userReleaseCalls)
				checked = true
				if cancelWhileQueued {
					cancel()
				} else {
					gate.observe(f.route, &f.accounts[0], false, true)
					gate.observe(f.route, &f.accounts[1], false, true)
				}
			}
			f.h.Embeddings(f.c)
			require.True(t, checked)
			require.Zero(t, lane.count)
			if cancelWhileQueued {
				f.slots.checkReleased(t, 1)
				require.Empty(t, f.upstream.ids)
				require.Empty(t, f.usage.created)
				require.False(t, f.c.Writer.Written())
			} else {
				f.slots.checkReleased(t, 2)
				require.Equal(t, []int{1}, f.upstream.attempts)
				require.Equal(t, http.StatusOK, f.rec.Code)
				require.Len(t, f.usage.created, 1)
				require.NotContains(t, gate.lanes, f.route)
			}
		})
	}
}

func TestOpenAIEmbeddingsFailoverStopsOnExecutionEvidence(t *testing.T) {
	for _, tc := range []struct {
		name         string
		status       int
		body, source string
		output       bool
	}{
		{"input reported", 429, `{"error":{"message":"rate limited"},"usage":{"prompt_tokens":5}}`, "upstream", false},
		{"total reported", 503, `{"error":{"code":"server_is_overloaded"},"usage":{"total_tokens":5}}`, "upstream", false},
		{"encoded vector", 429, `{"error":{"message":"rate limited"},"data":[{"embedding":"YQ=="}]}`, "absent", true},
		{"second vector", 503, `{"error":{"code":"server_is_overloaded"},"data":[{},{"embedding":[0.1,0]}]}`, "absent", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newEmbeddingsRecoveryFixture(t, embeddingsReply(tc.status, tc.body), embeddingsSuccess())
			f.c.Request = f.c.Request.WithContext(context.WithValue(f.c.Request.Context(), ctxkey.RequestID, "test-vector-request"))
			f.h.Embeddings(f.c)
			require.Equal(t, tc.status, f.rec.Code)
			require.Equal(t, []int{1}, f.upstream.attempts)
			f.slots.checkReleased(t, 1)
			require.Empty(t, f.usage.created)
			events := f.c.MustGet(service.OpsUpstreamErrorsKey).([]*service.OpsUpstreamErrorEvent)
			require.Len(t, events, 1)
			d := events[0].Billing
			require.NotNil(t, d)
			require.Equal(t, tc.source, d.UsageSource)
			require.Equal(t, tc.output, d.EffectiveOutput)
			require.True(t, d.ReviewRequired)
			require.Equal(t, "not_submitted", d.Outcome)
			require.Empty(t, d.UsageRequestIDSHA256)
		})
	}
}
