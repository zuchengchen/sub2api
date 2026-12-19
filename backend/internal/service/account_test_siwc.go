package service

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"net/url"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

func (s *AccountTestService) testOpenAIResponsesGatewayAccountConnection(c *gin.Context, account *Account, model, prompt string) error {
	if s.openaiGatewayService == nil {
		return s.sendErrorAndEnd(c, "Responses gateway is unavailable")
	}
	model = strings.TrimSpace(model)
	if account.IsSIWCEnabled() {
		model = account.GetMappedModel(model)
	}
	prompt = strings.TrimSpace(prompt)
	if prompt == "" {
		prompt = "hi"
	}
	body, err := json.Marshal(map[string]any{
		"model": model, "stream": true, "store": false,
		"input": []any{map[string]any{"type": "message", "role": "user", "content": []any{
			map[string]any{"type": "input_text", "text": prompt},
		}}},
		"reasoning": map[string]any{"effort": "medium"},
	})
	if err != nil {
		return s.sendErrorAndEnd(c, "Failed to create Responses test payload")
	}
	c.Header("Content-Type", "text/event-stream")
	c.Header("Cache-Control", "no-cache")
	c.Header("X-Accel-Buffering", "no")
	s.sendEvent(c, TestEvent{Type: "test_start", Model: model})

	probe := httptest.NewRecorder()
	probeCtx, _ := gin.CreateTestContext(probe)
	probeCtx.Request = c.Request.Clone(c.Request.Context())
	probeCtx.Request.URL = &url.URL{Path: "/v1/responses"}
	if scope, _ := resolveOpenAIWSExecutionScope(probeCtx, body, 0); scope == "" {
		probeCtx.Request.Header.Set("Session-Id", "account-test-"+uuid.NewString())
	}
	result, err := s.openaiGatewayService.Forward(probeCtx.Request.Context(), probeCtx, account, body)
	if err != nil {
		var failover *UpstreamFailoverError
		if errors.As(err, &failover) && failover.ClientMessage != "" {
			return s.sendErrorAndEnd(c, failover.ClientMessage)
		}
		return s.sendErrorAndEnd(c, err.Error())
	}

	var answer strings.Builder
	var completed bool
	for line := range bytes.SplitSeq(probe.Body.Bytes(), []byte("\n")) {
		payload, ok := extractOpenAISSEDataLine(string(line))
		if !ok {
			continue
		}
		var event struct {
			Type  string `json:"type"`
			Delta string `json:"delta"`
		}
		if json.Unmarshal([]byte(payload), &event) != nil {
			continue
		}
		switch event.Type {
		case "response.output_text.delta":
			if event.Delta != "" {
				answer.WriteString(event.Delta)
				s.sendEvent(c, TestEvent{Type: "content", Text: event.Delta})
			}
		case "response.completed":
			completed = true
		}
	}
	if result == nil || result.ClientDisconnect {
		return s.sendErrorAndEnd(c, "Responses gateway test response was interrupted")
	}
	if !completed {
		return s.sendErrorAndEnd(c, "Responses gateway test response ended before completion")
	}
	if strings.TrimSpace(answer.String()) == "" {
		return s.sendErrorAndEnd(c, "Responses gateway returned empty output")
	}
	s.sendEvent(c, TestEvent{Type: "test_complete", Success: true})
	return nil
}
