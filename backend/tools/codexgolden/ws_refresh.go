//go:build linux

package main

import (
	"errors"
	"fmt"
	"strings"
)

// In 90404dfbbc, preconnect_websocket retries unauthorized handshakes.
// startup_prewarm.rs can then hand the socket directly to a waiting turn.
// This exception applies only to the live WS refresh scenario. Run this on
// each capture independently, before comparing the two ordered lifecycles.
func validateWSUnauthorizedRefresh(recs []record) error {
	var lastSeq, denied, socket int
	var refreshed, completed bool
	var warmID string
	for _, r := range recs {
		if r.Seq <= lastSeq || r.Conn <= 0 {
			return errors.New("invalid WS refresh record order or connection")
		}
		lastSeq = r.Seq
		path, _, _ := strings.Cut(r.Target, "?")
		switch {
		case r.Kind == "ws_handshake":
			if r.Method != "GET" || !strings.HasSuffix(path, "/codex/responses") || socket != 0 {
				return fmt.Errorf("unexpected WS refresh upgrade %d", r.Seq)
			}
			if err := validateWSHandshakeOutcome(r); err != nil {
				return err
			}
			switch {
			case r.NativeResponse.Status == 401 && !refreshed:
				denied++
			case r.NativeResponse.Status == 101 && refreshed:
				socket = r.Conn
			default:
				return fmt.Errorf("out-of-order WS refresh handshake %d", r.Seq)
			}
		case strings.HasSuffix(path, "/oauth/token"):
			e := r.NativeResponse
			// The fixture starts with a stored credential. The CLI tries the
			// locally reloaded credential once before refreshing it remotely.
			if denied != 2 || refreshed || r.Kind != "http_request" || r.Method != "POST" ||
				e == nil || e.Status != 200 || e.RequestSeq != r.Seq || e.Conn != r.Conn ||
				e.RequestObservedAtUnixNano <= 0 || !e.Complete || e.WriteError || len(e.Events) != 0 {
				return fmt.Errorf("missing, repeated or unbound WS token refresh at %d", r.Seq)
			}
			v, err := nativeJSON(r.BodyJSON)
			grant, _ := v.(map[string]any)
			token, _ := grant["refresh_token"].(string)
			if err != nil || grant["grant_type"] != "refresh_token" || token == "" {
				return fmt.Errorf("invalid WS refresh grant at %d", r.Seq)
			}
			refreshed = true
		case r.Kind == "ws_message":
			if completed || socket != r.Conn || r.Frame == nil || !r.Frame.Masked || r.Frame.Opcode != 1 {
				return fmt.Errorf("unexpected WS refresh message %d", r.Seq)
			}
			response, err := nativeEvidenceState(r)
			if err != nil {
				return err
			}
			v, err := nativeJSON(r.BodyJSON)
			body, _ := v.(map[string]any)
			input, ok := body["input"].([]any)
			if err != nil || body["type"] != "response.create" || !ok {
				return fmt.Errorf("invalid WS refresh request %d", r.Seq)
			}
			prev, hasPrev := body["previous_response_id"]
			generate, explicit := body["generate"]
			if generate == false {
				if warmID != "" || hasPrev || len(input) != 0 || len(response.output) != 0 {
					return errors.New("duplicate or non-empty WS refresh prewarm")
				}
				warmID = response.id
				continue
			}
			if explicit && generate != true || hasPrev && (warmID == "" || prev != warmID) {
				return errors.New("invalid WS refresh generation or continuation")
			}
			if err := validateWSRefreshInput(input, warmID != ""); err != nil {
				return err
			}
			if len(response.output) == 0 || response.id == warmID {
				return errors.New("missing independent WS refresh business response")
			}
			last, _ := response.output[len(response.output)-1].(map[string]any)
			if last["type"] != "message" || last["role"] != "assistant" {
				return errors.New("WS refresh did not finish with an assistant message")
			}
			completed = true
		case strings.HasSuffix(path, "/codex/responses"):
			return errors.New("HTTP inference cannot satisfy the WS refresh scenario")
		}
	}
	if !completed {
		return errors.New("missing completed business turn after WS refresh")
	}
	return nil
}

// The pinned CLI emits the tool catalog, four developer messages, the
// environment and the fixture prompt. Without prewarm it must additionally
// establish the reasoning configuration on this first business request.
// The wire comparison checks the full contents, including item ordering.
func validateWSRefreshInput(input []any, warmed bool) error {
	if len(input) != 7 && len(input) != 8 || !warmed && len(input) != 8 {
		return errors.New("incomplete WS refresh first-turn input")
	}
	catalog, _ := input[0].(map[string]any)
	tools, _ := catalog["tools"].([]any)
	if catalog["type"] != "additional_tools" || catalog["role"] != "developer" || len(tools) == 0 {
		return errors.New("missing WS refresh tool catalog")
	}
	for i, raw := range input[1:7] {
		item, _ := raw.(map[string]any)
		content, _ := item["content"].([]any)
		role := "developer"
		if i >= 4 {
			role = "user"
		}
		if item["type"] != "message" || item["role"] != role || len(content) == 0 || role == "user" && len(content) != 1 {
			return fmt.Errorf("incomplete WS refresh message at input %d", i+1)
		}
		for _, block := range content {
			part, _ := block.(map[string]any)
			text, _ := part["text"].(string)
			if part["type"] != "input_text" || strings.TrimSpace(text) == "" ||
				i == 4 && !(strings.HasPrefix(text, "<environment_context>\n") && strings.HasSuffix(text, "\n</environment_context>")) ||
				i == 5 && text != "Reply with ok." {
				return fmt.Errorf("invalid WS refresh content at input %d", i+1)
			}
		}
	}
	if len(input) == 8 {
		update, _ := input[7].(map[string]any)
		reasoning, _ := update["reasoning"].(map[string]any)
		if update["type"] != "configuration_update" || reasoning["effort"] != "xhigh" {
			return errors.New("invalid WS refresh reasoning configuration")
		}
	}
	return nil
}
