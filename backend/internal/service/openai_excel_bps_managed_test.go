package service

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"image"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/openai"
	"github.com/Wei-Shaw/sub2api/internal/service/basispoints"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

type managedBPSTestUpstream struct {
	HTTPUpstream
	do func(*http.Request, string) (*http.Response, error)
}

func (u managedBPSTestUpstream) Do(req *http.Request, proxy string, _ int64, _ int) (*http.Response, error) {
	return u.do(req, proxy)
}

func managedBPSFixture(t *testing.T, handle func(*http.Request, string) (*http.Response, error)) (*OpenAIGatewayService, *Account, *connectionTypeRepo) {
	t.Helper()
	reauth, repo := connectionTypeService(AccountTypeOAuth)
	repo.managed = true
	const workspace = "synthetic-workspace"
	const token = "synthetic-selected-bps-grant"
	ref := &OpenAIAuthConnection{
		ID: "7119db32-87cb-4c29-88b6-ddf0f7617815", AccountID: 42,
		Kind: "bps", Revision: 1, Status: "active", RefreshState: "idle", Capabilities: []string{"responses"},
		ClientID: openai.ExcelClientID, Subject: "synthetic-user", IdentityVerified: true, Workspace: workspace,
	}
	repo.rows = []*OpenAIAuthConnection{ref, {
		ID: "f16d4a28-862c-4701-b271-4fe8c6355b29", AccountID: ref.AccountID,
		Kind: "codex", Revision: 1, Status: "active", RefreshState: "idle", Capabilities: []string{"responses"},
	}}
	account := &Account{
		ID: ref.AccountID, AuthConnectionID: ref.ID, AuthConnectionRevision: ref.Revision,
		Platform: PlatformOpenAI, Type: AccountTypeOAuth,
		Credentials: map[string]any{"access_token": token, "chatgpt_account_id": workspace, "client_id": openai.ExcelClientID, "expires_at": strconv.FormatInt(time.Now().Add(time.Hour).Unix(), 10)},
		Extra:       map[string]any{"openai_connection_kind": "bps"},
	}
	require.NoError(t, reauth.encryptConnectionCredentials(ref, shallowCopyMap(account.Credentials)))
	gateway := &OpenAIGatewayService{
		excelOAuthReauth: reauth,
		httpUpstream: managedBPSTestUpstream{do: func(req *http.Request, proxy string) (*http.Response, error) {
			require.Equal(t, "Bearer "+token, req.Header.Get("Authorization"))
			require.Equal(t, workspace, req.Header.Get("Chatgpt-Account-Id"))
			require.Equal(t, "chatgpt", req.Header.Get("X-Basispoints-Auth-Mode"))
			require.Empty(t, req.Header.Get("Cookie"))
			require.Empty(t, req.Header.Get(openAICodexTurnStateHeader))
			require.True(t, HTTPUpstreamRedirectsDisabled(req.Context()))
			return handle(req, proxy)
		}},
	}
	return gateway, account, repo
}

func managedBPSResponse(status int, body string) *http.Response {
	return &http.Response{StatusCode: status, Header: http.Header{"X-Request-Id": {"bps-synthetic-request"}}, Body: io.NopCloser(strings.NewReader(body))}
}

func managedBPSContext(body []byte) (*gin.Context, *httptest.ResponseRecorder) {
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader(body))
	c.Request.Header.Set("Cookie", "private-codex-session")
	c.Request.Header.Set(openAICodexTurnStateHeader, "private-turn")
	return c, recorder
}

func TestManagedBPSNativeAttachmentsUseSelectedExit(t *testing.T) {
	var pngBytes bytes.Buffer
	require.NoError(t, png.Encode(&pngBytes, image.NewRGBA(image.Rect(0, 0, 2, 3))))
	imageURL := "data:image/png;base64," + base64.StdEncoding.EncodeToString(pngBytes.Bytes())
	for _, stream := range []bool{false, true} {
		t.Run(fmt.Sprint(stream), func(t *testing.T) {
			targets := []string{}
			gateway, account, _ := managedBPSFixture(t, func(req *http.Request, proxy string) (*http.Response, error) {
				targets = append(targets, req.URL.String())
				require.Equal(t, "http://127.0.0.1:8040", proxy)
				if len(targets) == 1 {
					multipart, err := req.MultipartReader()
					require.NoError(t, err)
					part, err := multipart.NextPart()
					require.NoError(t, err)
					data, err := io.ReadAll(part)
					require.NoError(t, err)
					require.Equal(t, pngBytes.Bytes(), data)
					return managedBPSResponse(http.StatusOK, `{"openai_file_id":"file-native"}`), nil
				}
				wire, err := io.ReadAll(req.Body)
				require.NoError(t, err)
				require.Contains(t, string(wire), `"file_id":"file-native"`)
				require.NotContains(t, string(wire), "data:image")
				return managedBPSResponse(http.StatusOK, "data: "+`{"type":"response.completed","response":{"id":"resp_image","status":"completed","output":[],"usage":{"input_tokens":5,"output_tokens":1}}}`+"\n\n"), nil
			})
			proxy := &Proxy{ID: 2, Protocol: "http", Host: "127.0.0.1", Port: 8040, Status: StatusActive}
			account.Proxy = proxy
			account.ProxyID = &proxy.ID
			body := []byte(fmt.Sprintf(`{"model":"gpt-6-astra","stream":%v,"input":[{"role":"user","content":[{"type":"input_image","image_url":%q,"detail":"high"}]}]}`, stream, imageURL))
			c, rec := managedBPSContext(body)
			result, err := gateway.forwardExcelBPS(c.Request.Context(), c, account, body, time.Now())
			require.NoError(t, err)
			require.Equal(t, http.StatusOK, rec.Code)
			require.Contains(t, rec.Body.String(), "resp_image")
			require.Equal(t, []string{basispoints.AttachmentsURL, basispoints.ResponsesURL}, targets)
			require.Equal(t, account.AuthConnectionID, result.AuthConnectionID)
			require.Equal(t, "bps-synthetic-request", result.RequestID)
			require.Equal(t, 5, result.Usage.InputTokens)
		})
	}
}

func TestManagedBPSRejectsRevisedConnectionBetweenUploadAndGeneration(t *testing.T) {
	var pngBytes bytes.Buffer
	require.NoError(t, png.Encode(&pngBytes, image.NewRGBA(image.Rect(0, 0, 1, 1))))
	imageURL := "data:image/png;base64," + base64.StdEncoding.EncodeToString(pngBytes.Bytes())
	body := []byte(fmt.Sprintf(`{"model":"gpt-6-astra","input":[{"role":"user","content":[{"type":"input_image","image_url":%q}]}]}`, imageURL))
	sends := 0
	var repo *connectionTypeRepo
	gateway, account, repo := managedBPSFixture(t, func(req *http.Request, _ string) (*http.Response, error) {
		sends++
		require.Equal(t, basispoints.AttachmentsURL, req.URL.String())
		repo.rows[0].Revision++
		return managedBPSResponse(http.StatusOK, `{"openai_file_id":"file-native"}`), nil
	})
	c, rec := managedBPSContext(body)
	result, err := gateway.forwardExcelBPS(c.Request.Context(), c, account, body, time.Now())
	require.Error(t, err)
	require.Nil(t, result)
	require.Equal(t, http.StatusBadGateway, rec.Code)
	require.Equal(t, 1, sends)
}

func TestManagedBPSToolRepairBindsSelectedConnection(t *testing.T) {
	for _, revise := range []bool{false, true} {
		t.Run(fmt.Sprint(revise), func(t *testing.T) {
			sends := 0
			var repo *connectionTypeRepo
			gateway, account, repo := managedBPSFixture(t, func(req *http.Request, _ string) (*http.Response, error) {
				sends++
				wire, err := io.ReadAll(req.Body)
				require.NoError(t, err)
				require.Equal(t, basispoints.ResponsesURL, req.URL.String())
				require.Equal(t, "gpt-6-astra", gjson.GetBytes(wire, "model").String())
				if sends == 1 {
					if revise {
						repo.rows[0].Revision++
					}
					return managedBPSToolResponse(t, "missing", "original", 5), nil
				}
				require.Contains(t, string(wire), "No client tool from that response was executed")
				return managedBPSToolResponse(t, "shell", "corrected", 7), nil
			})
			body := []byte(`{"model":"gpt-6-astra","input":"run pwd","tools":[{"type":"function","name":"shell","parameters":{"type":"object","required":["cmd"],"properties":{"cmd":{"type":"string"}}}}]}`)
			c, rec := managedBPSContext(body)
			result, err := gateway.forwardExcelBPS(c.Request.Context(), c, account, body, time.Now())
			if revise {
				require.Error(t, err)
				require.Equal(t, http.StatusBadGateway, rec.Code)
				require.Equal(t, 1, sends)
				return
			}
			require.NoError(t, err)
			require.Equal(t, 2, sends)
			require.Equal(t, http.StatusOK, rec.Code)
			require.Equal(t, 12, result.Usage.InputTokens)
			require.Contains(t, rec.Body.String(), `"name":"shell"`)
			require.NotContains(t, rec.Body.String(), `"name":"missing"`)
		})
	}
}

func managedBPSToolResponse(t *testing.T, name, id string, tokens int) *http.Response {
	t.Helper()
	call, err := json.Marshal(map[string]any{"name": name, "arguments": map[string]string{"cmd": "pwd"}})
	require.NoError(t, err)
	event, err := json.Marshal(map[string]any{
		"type": "response.completed",
		"response": map[string]any{
			"id": id, "status": "completed",
			"usage": map[string]int{"input_tokens": tokens, "output_tokens": 1},
			"output": []map[string]any{{
				"id": "fc_" + id, "call_id": "call_" + id, "type": "function_call",
				"name": "run_officejs", "arguments": map[string]string{"code": string(call)},
			}},
		},
	})
	require.NoError(t, err)
	return managedBPSResponse(http.StatusOK, "data: "+string(event)+"\n\n")
}

func TestManagedBPSUpstreamHTTPFailurePolicy(t *testing.T) {
	for _, status := range []int{http.StatusTooManyRequests, http.StatusForbidden, http.StatusBadGateway, http.StatusFound} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			sends := 0
			gateway, account, repo := managedBPSFixture(t, func(req *http.Request, _ string) (*http.Response, error) {
				sends++
				raw := `{"error":{"message":"private upstream content"}}`
				if status == http.StatusTooManyRequests {
					raw = fmt.Sprintf(`{"error":{"type":"usage_limit_reached","resets_at":%d,"message":"private upstream content"}}`, time.Now().Add(10*time.Minute).Unix())
				}
				resp := managedBPSResponse(status, raw)
				resp.Header.Set("Retry-After", "30")
				resp.Header.Set("Location", "https://example.invalid")
				return resp, nil
			})
			body := []byte(`{"model":"gpt-6-astra","input":"hello"}`)
			c, rec := managedBPSContext(body)
			result, err := gateway.forwardExcelBPS(c.Request.Context(), c, account, body, time.Now())
			require.Error(t, err)
			require.Nil(t, result)
			require.Equal(t, 1, sends)
			require.NotContains(t, rec.Body.String(), "private upstream content")
			require.EqualValues(t, 1, repo.rows[1].Revision)
			require.Nil(t, repo.rows[1].CooldownUntil)
			require.Empty(t, rec.Header().Get("Location"))
			switch status {
			case http.StatusTooManyRequests:
				var failover *UpstreamFailoverError
				require.ErrorAs(t, err, &failover)
				require.Equal(t, ExcelBPSRateLimitedReason, failover.Reason)
				require.Equal(t, "30", failover.ResponseHeaders.Get("Retry-After"))
				require.False(t, c.Writer.Written())
				require.True(t, gateway.isOpenAIAccountRuntimeBlocked(account))
				require.Nil(t, repo.rows[0].CooldownUntil)
			case http.StatusForbidden:
				require.Equal(t, status, rec.Code)
				require.NotNil(t, repo.rows[0].CooldownUntil)
			default:
				require.Equal(t, http.StatusBadGateway, rec.Code)
				require.Nil(t, repo.rows[0].CooldownUntil)
			}
		})
	}
}

type managedBPSAccountPolicyRepo struct {
	AccountRepository
	accountID int64
	reason    string
}

func (r *managedBPSAccountPolicyRepo) SetError(_ context.Context, id int64, reason string) error {
	r.accountID = id
	r.reason = reason
	return nil
}

func TestManagedBPSAuthenticationRejectionUsesSharedPolicy(t *testing.T) {
	for _, attach := range []bool{false, true} {
		for _, status := range []int{http.StatusUnauthorized, http.StatusForbidden} {
			for _, workspaceLocked := range []bool{false, true} {
				t.Run(fmt.Sprintf("attach=%t/status=%d/workspace=%t", attach, status, workspaceLocked), func(t *testing.T) {
					body := []byte(`{"model":"gpt-6-astra","input":"hello"}`)
					destination := basispoints.ResponsesURL
					if attach {
						var pngBytes bytes.Buffer
						require.NoError(t, png.Encode(&pngBytes, image.NewRGBA(image.Rect(0, 0, 1, 1))))
						imageURL := "data:image/png;base64," + base64.StdEncoding.EncodeToString(pngBytes.Bytes())
						body = []byte(fmt.Sprintf(`{"model":"gpt-6-astra","input":[{"role":"user","content":[{"type":"input_image","image_url":%q}]}]}`, imageURL))
						destination = basispoints.AttachmentsURL
					}
					sends := 0
					gateway, account, repo := managedBPSFixture(t, func(req *http.Request, _ string) (*http.Response, error) {
						sends++
						require.Equal(t, destination, req.URL.String())
						code := "credential_rejected"
						if workspaceLocked {
							code = "deactivated_workspace"
						}
						return managedBPSResponse(status, fmt.Sprintf(`{"error":{"code":%q,"message":"raw synthetic-selected-bps-grant"}}`, code)), nil
					})
					state := &managedBPSAccountPolicyRepo{}
					gateway.rateLimitService = NewRateLimitService(state, nil, &config.Config{}, nil)
					c, rec := managedBPSContext(body)
					result, err := gateway.forwardExcelBPS(c.Request.Context(), c, account, body, time.Now())
					require.Error(t, err)
					require.Nil(t, result)
					require.Equal(t, status, rec.Code)
					require.Equal(t, 1, sends)
					selected, err := gateway.excelOAuthReauth.readConnectionCredentials(repo.rows[0])
					require.NoError(t, err)
					switch {
					case workspaceLocked:
						require.Equal(t, account.ID, state.accountID)
						require.Equal(t, "OpenAI upstream account or workspace is unavailable", state.reason)
						require.True(t, gateway.isOpenAIAccountRuntimeBlocked(account))
						require.EqualValues(t, 1, repo.rows[0].Revision)
						require.Equal(t, account.GetCredential("expires_at"), selected["expires_at"])
					case status == http.StatusUnauthorized:
						require.Zero(t, state.accountID)
						require.EqualValues(t, 2, repo.rows[0].Revision)
						require.Equal(t, "0", selected["expires_at"])
						require.Nil(t, repo.rows[0].CooldownUntil)
					default:
						require.Zero(t, state.accountID)
						require.EqualValues(t, 2, repo.rows[0].Revision)
						require.Equal(t, account.GetCredential("expires_at"), selected["expires_at"])
						require.NotNil(t, repo.rows[0].CooldownUntil)
					}
					require.EqualValues(t, 1, repo.rows[1].Revision)
					require.Nil(t, repo.rows[1].CooldownUntil)
					require.NotContains(t, rec.Body.String(), "synthetic-selected-bps-grant")
				})
			}
		}
	}
}
