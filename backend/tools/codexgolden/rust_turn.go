//go:build linux

package main

import (
	"bytes"
	"errors"
	"mime"
	"regexp"
	"strings"

	"github.com/Wei-Shaw/sub2api/internal/pkg/codextransport"
)

const rustTurnTarget = "/backend-api/codex/responses"

var rustTurnDigest = regexp.MustCompile("^[0-9a-f]{64}$")

func rustTurnScope(q codextransport.Request) string {
	key, ok := strings.CutPrefix(q.Scope, "turn-h1-v1:")
	if !ok || !rustTurnDigest.MatchString(key) || customCARecording() ||
		q.Op != "http" || q.Method != "POST" || q.URL != "https://chatgpt.com"+rustTurnTarget ||
		q.Compress || q.BodyLen <= 0 {
		return ""
	}
	for _, h := range q.Headers {
		if strings.EqualFold(h[0], "connection") {
			return ""
		}
	}
	// The scope is an internal pool key. Record equality, never the key.
	return fixtureSHA([]byte(q.Scope))
}

func rustTurnHeaders(h rustHead) bool {
	if h.Status != 200 || h.Protocol != "HTTP/1.1" || "codex-cli "+h.Version != matrixCLI {
		return false
	}
	eventStream := false
	for _, kv := range h.Headers {
		switch strings.ToLower(kv[0]) {
		case "content-encoding", "trailer", "upgrade":
			return false
		case "connection":
			if !strings.EqualFold(kv[1], "keep-alive") {
				return false
			}
		case "content-type":
			media, _, err := mime.ParseMediaType(kv[1])
			if eventStream || err != nil || media != "text/event-stream" {
				return false
			}
			eventStream = true
		}
	}
	return eventStream
}

// Check the recorder's exact fixture framing before forwarding K. The full
// SSE bytes, event lifecycle and upstream write are checked again in proof.
func rustTurnTerminal(body []byte) bool {
	data, ok := bytes.CutSuffix(body, []byte("\n\n"))
	if !ok || !bytes.HasPrefix(data, []byte("event: response.created\ndata: ")) {
		return false
	}
	_, terminal, ok := bytes.Cut(data, []byte("\n\nevent: response.completed\ndata: "))
	if !ok {
		return false
	}
	value, err := nativeJSON(terminal)
	event, _ := value.(map[string]any)
	response, _ := event["response"].(map[string]any)
	id, _ := response["id"].(string)
	return err == nil && event["type"] == "response.completed" && id != "" && response["status"] == "completed"
}

type rustTurnHistory map[int]struct {
	seq, ordinal, ipc int
	scope             string
	confirmed         bool
}

// A receipt authorizes a future checkout, not proof it happened. Verify
// actual reuse using the witnessed connection and its on-wire request order.
func (seen rustTurnHistory) observe(p rustProof, r record, e rustIPCExchange) error {
	current := "codex-cli "+p.Before.Version == matrixCLI
	eligible := current && p.Trust == "system_roots_namespace" &&
		r.Kind == "http_request" && r.Method == "POST" && r.Target == rustTurnTarget &&
		r.Proto == "HTTP/1.1" && r.H2 == nil && r.BodyWireLen > 0
	if e.TurnScope != "" || e.TurnConfirmed {
		if !eligible || !rustTurnDigest.MatchString(e.TurnScope) {
			return errors.New("invalid Rust turn scope or path")
		}
		if e.TurnConfirmed {
			if !e.Finished || e.Status != 200 || e.Chunks <= 0 {
				return errors.New("Rust turn confirmed without final data")
			}
			if state, err := nativeEvidenceState(r); err != nil || state.id == "" {
				return errors.New("Rust turn confirmed without a complete upstream response")
			}
		}
	}
	if !current || r.Kind != "http_request" || r.Target != rustTurnTarget || r.Proto != "HTTP/1.1" {
		return nil
	}
	prev, found := seen[r.Conn]
	if r.ConnReq != prev.ordinal+1 || (found && (!prev.confirmed || !eligible ||
		prev.scope != e.TurnScope || r.Seq <= prev.seq || e.Index <= prev.ipc)) {
		return errors.New("unconfirmed, cross-scope or reordered Rust H1 reuse")
	}
	prev.seq, prev.ordinal, prev.ipc, prev.scope, prev.confirmed = r.Seq, r.ConnReq, e.Index, e.TurnScope, e.TurnConfirmed
	seen[r.Conn] = prev
	return nil
}
