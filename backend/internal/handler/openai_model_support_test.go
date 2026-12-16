//go:build unit

package handler

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
)

type modelRetryRepo struct {
	openAIImagesFailoverAccountRepo
}

func (modelRetryRepo) SetOpenAIModelCooldownIfUnchanged(context.Context, *service.Account, string, time.Time, string) (bool, error) {
	return true, nil
}

type modelRetryTransport struct{ *astraProCapturedUpstream }

func (u modelRetryTransport) Do(req *http.Request, proxy string, id int64, n int) (*http.Response, error) {
	resp, err := u.astraProCapturedUpstream.Do(req, proxy, id, n)
	resp.Request = req
	return resp, err
}

func TestOpenAIModelUnavailableRetryOnlyAfterProvenSupport(t *testing.T) {
	const rejection = `{"error":{"type":"invalid_request_error","code":"unsupported_model","param":"model","scope":"account","model":"gpt-5.4","message":"Model not supported on this account."}}`
	for _, tc := range []struct {
		name, body  string
		warm, retry bool
	}{
		{"supported alternate", rejection, true, true},
		{"no prior success", rejection, false, false},
		{"unknown model", strings.Replace(rejection, "unsupported_model", "model_not_found", 1), true, false},
		{"permissions", strings.Replace(rejection, "unsupported_model", "model_permission_denied", 1), true, false},
		{"usage", `{"usage":{"input_tokens":1},` + rejection[1:], true, false},
		{"ambiguous", `{"error":{},` + rejection[1:], true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, b := pressureAccount(1, "one"), pressureAccount(2, "two")
			for _, account := range []*service.Account{a, b} {
				account.Schedulable = true
				account.Status = service.StatusActive
				account.Priority = int(account.ID)
				account.Type = service.AccountTypeOAuth
				account.Credentials = map[string]any{"access_token": account.GetCredential("api_key")}
			}
			reject := &http.Response{StatusCode: 400, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(tc.body))}
			success := func() *http.Response {
				r := astra200()
				r.Body = io.NopCloser(strings.NewReader(strings.ReplaceAll(astraProSuccessResponse, "gpt-6.3-astra", "gpt-5.4")))
				return r
			}
			seq := []*http.Response{reject, success()}
			if tc.warm {
				seq = append([]*http.Response{astra403(), success()}, seq...)
			}
			u := modelRetryTransport{newAstraProCapturedUpstream(seq...)}
			h := newResponsesTestHandlerWithRepo(t, u, modelRetryRepo{openAIImagesFailoverAccountRepo{accounts: []service.Account{*a, *b}}})
			if tc.warm {
				c, w := newOpenAIResponsesFailoverTestContext(t, t.Context())
				h.Responses(c)
				require.Equal(t, 200, w.Code, w.Body.String())
				require.NotEmpty(t, h.modelSupport.routes)
			}
			c, w := newOpenAIResponsesFailoverTestContext(t, t.Context())
			h.Responses(c)
			_, ids, _ := u.snapshot()
			if tc.warm {
				require.GreaterOrEqual(t, len(ids), 3)
				ids = ids[2:]
			}
			if tc.retry {
				require.Equal(t, []int64{1, 2}, ids, w.Body.String())
				require.Equal(t, 200, w.Code)
			} else {
				require.Equal(t, []int64{1}, ids)
				require.GreaterOrEqual(t, w.Code, 400)
			}
		})
	}
}

func TestOpenAIModelUnavailableNoCrossRouteReplay(t *testing.T) {
	a, b := pressureAccount(1, "primary"), pressureAccount(2, "alternate")
	route := overloadRoute{37, "m", "chat"}
	var cache modelSupportCache
	record := func() {
		cache.observe(route, b, &service.OpenAIForwardResult{UpstreamModel: "m", UpstreamResponseModel: "m", UpstreamEndpoint: "/v1/responses", Usage: service.OpenAIUsage{OutputTokens: 1}})
	}
	cache.observe(route, b, &service.OpenAIForwardResult{UpstreamResponseModel: "alias", UpstreamEndpoint: "/v1/responses", Usage: service.OpenAIUsage{OutputTokens: 1}})
	require.Nil(t, cache.plan(route, a, []byte(`{"input":"hi"}`)))
	record()
	for _, unsafe := range []string{`{"input":"hi","previous_response_id":"resp_1"}`, `{"input":[{"type":"item_reference","id":"m"}]}`, `{"messages":[{"role":"tool","content":"done"}]}`, `{"input":"hi","tools":[]}`, `{"input":"hi","messages":[{"role":"tool","content":"done"}]}`, `{"input":"hi","input":"another"}`, `{"messages":"text"}`} {
		require.Nil(t, cache.plan(route, a, []byte(unsafe)))
	}
	plan := cache.plan(route, a, []byte(`{"input":"hi"}`))
	require.NotNil(t, plan)
	require.True(t, plan.allowedAccount(route, b))
	require.False(t, plan.allowedAccount(overloadRoute{37, "m2", "chat"}, b))
	require.False(t, plan.allowedAccount(overloadRoute{87, "m", "chat"}, b))
	require.False(t, plan.allowedAccount(overloadRoute{37, "m", "messages"}, b))
	b.Credentials["api_key"] = "changed"
	require.False(t, plan.allowedAccount(route, b))
	rate := 2.0
	b.RateMultiplier = &rate
	record()
	require.Nil(t, cache.plan(route, a, []byte(`{"input":"hi"}`)))
}
