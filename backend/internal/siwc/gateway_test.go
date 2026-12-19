package siwc

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

const siwcCreated = `{"type":"response.created","response":{"id":"resp_test","object":"response","model":"gpt-6.3-astra","status":"in_progress","output":[]}}`
const siwcDelta = `{"type":"response.output_text.delta","output_index":0,"content_index":0,"delta":"True"}`
const siwcCompleted = `{"type":"response.completed","response":{"id":"resp_test","object":"response","model":"gpt-6.3-astra","status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"True","annotations":[]}]}],"upstream_extra":"retained"}}`
const siwcFailed = `{"type":"response.failed","response":{"id":"resp_test","object":"response","model":"gpt-6.3-astra","status":"failed","output":[],"error":{"code":"invalid_prompt","message":"unsafe raw upstream diagnostic"}}}`

func runGateway(format Format, request string, send func(context.Context, []byte) (*http.Response, error)) *httptest.ResponseRecorder {
	writer := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(writer)
	ctx.Request = httptest.NewRequest(http.MethodPost, "/test", strings.NewReader(request))
	Forward(ctx, format, send)
	return writer
}

func sseResponse(events ...string) *http.Response {
	var body strings.Builder
	for _, event := range events {
		body.WriteString("data: " + event + "\r\n\r\n")
	}
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": {"text/event-stream; charset=utf-8"}, "X-Request-Id": {"req_siwc_test"}},
		Body:       io.NopCloser(strings.NewReader(body.String())),
	}
}

func TestSIWCGatewayThreeFormats(t *testing.T) {
	for _, tc := range []struct {
		name           string
		format         Format
		input          string
		bufferedMarker string
		streamMarker   string
	}{
		{"responses", Responses, `"input":"Reply True"`, `"upstream_extra":"retained"`, "event: response.completed"},
		{"chat", ChatCompletions, `"messages":[{"role":"user","content":"Reply True"}]`, `"object":"chat.completion"`, "data: [DONE]"},
		{"messages", Messages, `"messages":[{"role":"user","content":"Reply True"}],"max_tokens":40`, `"type":"message"`, "event: message_stop"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, stream := range []bool{false, true} {
				streamName := "buffered"
				if stream {
					streamName = "streamed"
				}
				t.Run(streamName, func(t *testing.T) {
					request := `{"model":"gpt-6.3-astra","stream":` + strconv.FormatBool(stream) + `,"store":true,"metadata":{"hidden":true},` + tc.input + `}`
					sends := 0
					writer := runGateway(tc.format, request, func(_ context.Context, body []byte) (*http.Response, error) {
						sends++
						var upstream map[string]any
						require.NoError(t, json.Unmarshal(body, &upstream))
						require.Equal(t, "gpt-6.3-astra", upstream["model"])
						require.Equal(t, true, upstream["stream"])
						require.Equal(t, false, upstream["store"])
						require.NotContains(t, upstream, "metadata")
						require.NotContains(t, upstream, "max_output_tokens")
						require.NotContains(t, upstream, "messages")
						require.Len(t, upstream["input"], 1)
						return sseResponse(siwcCreated, siwcDelta, siwcCompleted), nil
					})
					require.Equal(t, 1, sends)
					require.Equal(t, http.StatusOK, writer.Code)
					require.Equal(t, "req_siwc_test", writer.Header().Get("X-Request-Id"))
					require.Contains(t, writer.Body.String(), "True")
					if stream {
						require.Contains(t, writer.Header().Get("Content-Type"), "text/event-stream")
						require.Contains(t, writer.Body.String(), tc.streamMarker)
					} else {
						require.Contains(t, writer.Header().Get("Content-Type"), "application/json")
						require.Contains(t, writer.Body.String(), tc.bufferedMarker)
					}
				})
			}
		})
	}
}

func TestSIWCGatewayIneligible(t *testing.T) {
	writer := runGateway(Responses, `{"model":"gpt-6.3-astra","input":[],"stream":true}`, func(_ context.Context, _ []byte) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusForbidden,
			Header:     http.Header{"Content-Type": {"application/json"}, "Set-Cookie": {"test=secret"}},
			Body:       io.NopCloser(strings.NewReader(`{"error":{"code":"subscription_sharing_user_not_eligible","message":"unsafe raw upstream diagnostic"}}`)),
		}, nil
	})
	require.Equal(t, http.StatusForbidden, writer.Code)
	require.Contains(t, writer.Body.String(), "subscription_sharing_user_not_eligible")
	require.NotContains(t, writer.Body.String(), "unsafe raw upstream diagnostic")
	require.Empty(t, writer.Header().Get("Set-Cookie"))
}

func TestSIWCGatewayDoesNotCompleteFailedStreams(t *testing.T) {
	for _, tc := range []struct {
		name          string
		format        Format
		input         string
		terminal      string
		failureMarker string
		successMarker string
	}{
		{"responses_failed", Responses, `"input":[]`, siwcFailed, "event: response.failed", "event: response.completed"},
		{"chat_failed", ChatCompletions, `"messages":[{"role":"user","content":"Reply True"}]`, siwcFailed, "invalid_prompt", "data: [DONE]"},
		{"messages_failed", Messages, `"messages":[{"role":"user","content":"Reply True"}],"max_tokens":40`, siwcFailed, "event: error", "event: message_stop"},
		{"responses_truncated", Responses, `"input":[]`, "[DONE]", "siwc_incomplete_stream", "event: response.completed"},
		{"chat_truncated", ChatCompletions, `"messages":[{"role":"user","content":"Reply True"}]`, "[DONE]", "siwc_incomplete_stream", "data: [DONE]"},
		{"messages_truncated", Messages, `"messages":[{"role":"user","content":"Reply True"}],"max_tokens":40`, "[DONE]", "siwc_incomplete_stream", "event: message_stop"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			writer := runGateway(tc.format, `{"model":"gpt-6.3-astra","stream":true,`+tc.input+`}`, func(_ context.Context, _ []byte) (*http.Response, error) {
				return sseResponse(siwcCreated, siwcDelta, tc.terminal), nil
			})
			require.Equal(t, http.StatusOK, writer.Code)
			require.Contains(t, writer.Body.String(), tc.failureMarker)
			require.NotContains(t, writer.Body.String(), tc.successMarker)
			require.NotContains(t, writer.Body.String(), "unsafe raw upstream diagnostic")
		})
	}
}

func TestSIWCGatewayRejectsMissingContextAndUnsupportedTools(t *testing.T) {
	for _, tc := range []struct{ body, code string }{
		{`"previous_response_id":"resp_other"`, "unsupported_context"},
		{`"tools":[{"type":"file_search"}]`, "unsupported_tool"},
		{`"input":[{"type":"additional_tools","tools":[{"type":"mcp"}]}]`, "unsupported_tool"},
	} {
		writer := runGateway(Responses, `{"model":"gpt-6.3-astra",`+tc.body+`}`, func(_ context.Context, _ []byte) (*http.Response, error) {
			t.Fatal("invalid request reached the upstream")
			return nil, nil
		})
		require.Equal(t, http.StatusBadRequest, writer.Code)
		require.Contains(t, writer.Body.String(), tc.code)
	}
}

func TestSIWCGatewayHidesSenderAndMalformedUpstreamErrors(t *testing.T) {
	for _, name := range []string{"transport", "notSSE", "firstFailedFrame", "badCompletedFrame"} {
		t.Run(name, func(t *testing.T) {
			writer := runGateway(Responses, `{"model":"gpt-6.3-astra","input":[],"stream":true}`, func(_ context.Context, _ []byte) (*http.Response, error) {
				switch name {
				case "transport":
					return nil, errors.New("unsafe raw upstream diagnostic")
				case "notSSE":
					return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader("unsafe raw upstream diagnostic"))}, nil
				case "firstFailedFrame":
					return sseResponse(siwcFailed), nil
				default:
					return sseResponse(`{"type":"response.completed","response":{"id":"resp_test","model":"gpt-6.3-astra","status":"failed"}}`), nil
				}
			})
			require.NotContains(t, writer.Body.String(), "unsafe raw upstream diagnostic")
			if name == "firstFailedFrame" {
				require.Equal(t, http.StatusOK, writer.Code)
				require.Contains(t, writer.Body.String(), "event: response.failed")
			} else {
				require.Equal(t, http.StatusBadGateway, writer.Code)
			}
		})
	}
}

func TestSIWCGatewayNormalizesToolsAndReasoning(t *testing.T) {
	request := `{
		"model":"gpt-6.3-astra",
		"tools":[{"type":"function","name":"local_lookup"},{"type":"web_search"}],
		"input":[
			{"type":"message","role":"system","content":"A system message"},
			{"type":"configuration_update","reasoning":{"effort":"xhigh"}},
			{"type":"additional_tools","role":"developer","tools":[{"type":"function","name":"late_lookup"}]},
			{"type":"message","role":"user","content":"Reply True"}
		]
	}`
	writer := runGateway(Responses, request, func(_ context.Context, body []byte) (*http.Response, error) {
		var upstream struct {
			Input []struct {
				Type, Role string
			}
			Tools []struct {
				Type, Name string
				Tools      []struct {
					Type, Name string
				}
			}
			Reasoning struct{ Effort string }
		}
		require.NoError(t, json.Unmarshal(body, &upstream))
		require.Len(t, upstream.Input, 3)
		require.Equal(t, "developer", upstream.Input[0].Role)
		require.Equal(t, "additional_tools", upstream.Input[1].Type)
		require.Equal(t, "user", upstream.Input[2].Role)
		require.Len(t, upstream.Tools, 2)
		require.Equal(t, "web_search", upstream.Tools[0].Type)
		require.Equal(t, "namespace", upstream.Tools[1].Type)
		require.Len(t, upstream.Tools[1].Tools, 1)
		require.Equal(t, "local_lookup", upstream.Tools[1].Tools[0].Name)
		require.Equal(t, "xhigh", upstream.Reasoning.Effort)
		return sseResponse(siwcCompleted), nil
	})
	require.Equal(t, http.StatusOK, writer.Code)
}

func TestSIWCGatewayBufferedStreamFailure(t *testing.T) {
	for _, tc := range []struct {
		name, terminal, code string
		status               int
	}{
		{"failed", siwcFailed, "invalid_prompt", http.StatusBadRequest},
		{"truncated", "[DONE]", "siwc_incomplete_stream", http.StatusBadGateway},
	} {
		t.Run(tc.name, func(t *testing.T) {
			writer := runGateway(Responses, `{"model":"gpt-6.3-astra","stream":false,"input":[]}`, func(_ context.Context, _ []byte) (*http.Response, error) {
				return sseResponse(siwcCreated, siwcDelta, tc.terminal), nil
			})
			require.Equal(t, tc.status, writer.Code)
			require.Contains(t, writer.Body.String(), tc.code)
			require.NotContains(t, writer.Body.String(), "True")
			require.NotContains(t, writer.Body.String(), "unsafe raw upstream diagnostic")
		})
	}
}
