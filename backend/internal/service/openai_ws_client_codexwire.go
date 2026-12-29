package service

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/codextransport"
	"github.com/Wei-Shaw/sub2api/internal/pkg/codexwire"
	"github.com/Wei-Shaw/sub2api/internal/pkg/tlsfingerprint"
	openaiwsv2 "github.com/Wei-Shaw/sub2api/internal/service/openai_ws_v2"
	coderws "github.com/coder/websocket"
)

// codexWireClientConn wraps codexwire.WSConn to satisfy openAIWSClientConn and
// the optional pool interfaces used by the v2 forwarder. Error mapping:
// ErrClosedByPeer surfaces as coderws.CloseError so the existing close-status
// classifiers keep working.
type codexWireClientConn struct {
	conn          *codexwire.WSConn
	codexEligible bool
}

var _ openAIWSClientConn = (*codexWireClientConn)(nil)
var _ openaiwsv2.FrameConn = (*codexWireClientConn)(nil)

func (c *codexWireClientConn) WriteJSON(ctx context.Context, value any) error {
	if c == nil || c.conn == nil {
		return errOpenAIWSConnClosed
	}
	if ctx == nil {
		ctx = context.Background()
	}
	return c.conn.WriteJSON(ctx, value)
}

func (c *codexWireClientConn) ReadMessage(ctx context.Context) ([]byte, error) {
	if c == nil || c.conn == nil {
		return nil, errOpenAIWSConnClosed
	}
	if ctx == nil {
		ctx = context.Background()
	}
	payload, err := c.conn.ReadMessage(ctx)
	if err != nil {
		return nil, mapCodexWireReadError(err)
	}
	return payload, nil
}

func (c *codexWireClientConn) ReadFrame(ctx context.Context) (coderws.MessageType, []byte, error) {
	if c == nil || c.conn == nil {
		return coderws.MessageText, nil, errOpenAIWSConnClosed
	}
	if ctx == nil {
		ctx = context.Background()
	}
	opcode, payload, err := c.conn.ReadFrame(ctx)
	if err != nil {
		return coderws.MessageText, nil, mapCodexWireReadError(err)
	}
	if opcode == 2 {
		return coderws.MessageBinary, payload, nil
	}
	return coderws.MessageText, payload, nil
}

func (c *codexWireClientConn) WriteFrame(ctx context.Context, msgType coderws.MessageType, payload []byte) error {
	if c == nil || c.conn == nil {
		return errOpenAIWSConnClosed
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if msgType == coderws.MessageBinary {
		return c.conn.WriteMessageBinary(ctx, payload)
	}
	return c.conn.WriteMessage(ctx, payload)
}

func (c *codexWireClientConn) Ping(ctx context.Context) error {
	if c == nil || c.conn == nil {
		return errOpenAIWSConnClosed
	}
	if ctx == nil {
		ctx = context.Background()
	}
	return c.conn.Ping(ctx)
}

// RequiresReaderLoop: control frames are only consumed inside ReadMessage,
// same contract as the coder/websocket conn.
func (*codexWireClientConn) RequiresReaderLoop() bool { return true }

func (*codexWireClientConn) SupportsIdlePingWithoutReader() bool { return false }

func (c *codexWireClientConn) UpstreamPingCount() int64 {
	if c == nil || c.conn == nil {
		return 0
	}
	return c.conn.UpstreamPingCount()
}

func (c *codexWireClientConn) Close() error {
	if c == nil || c.conn == nil {
		return nil
	}
	// Codex Responses drops its WebSocket owner without sending Close.
	// Live has a separate adapter that explicitly sends code 1000.
	_ = c.conn.CloseNow()
	return nil
}

func (c *codexWireClientConn) CloseNow() error {
	if c == nil || c.conn == nil {
		return nil
	}
	_ = c.conn.CloseNow()
	return nil
}

func mapCodexWireReadError(err error) error {
	var peerErr *codexwire.ErrClosedByPeer
	if errors.As(err, &peerErr) && peerErr != nil {
		return coderws.CloseError{
			Code:   coderws.StatusCode(peerErr.Code),
			Reason: peerErr.Reason,
		}
	}
	if errors.Is(err, codexwire.ErrClosed) {
		return errOpenAIWSConnClosed
	}
	return err
}

// codexWireTLSProfileName resolves the ClientHello profile for the codex lane.
// Account extras may override ("codex_tls_profile": "rustls"|"nodejs24"|"none").
func codexWireTLSProfileName(account *Account) string {
	if account != nil {
		if name := account.GetExtraString("codex_tls_profile"); name != "" {
			return name
		}
	}
	return "rustls"
}

// dialOpenAIWSForAccount shares the exact Codex lane across pool and passthrough.
// Returns conn + status + handshake response headers, matching the signature of
// openAIWSClientDialer.Dial.
func dialOpenAIWSForAccount(ctx context.Context, cfg *config.Config, req openAIWSAcquireRequest, headers http.Header, fallback openAIWSClientDialer) (openAIWSClientConn, int, http.Header, error) {
	target, _ := url.Parse(req.WSURL)
	// The raw lane tunnels TLS only. Keep explicit plaintext proxy routes on
	// the existing dialer rather than silently bypassing their configured proxy.
	plaintextProxy := target != nil && (target.Scheme == "ws" || target.Scheme == "http") && strings.TrimSpace(req.ProxyURL) != ""
	eligible := RustCodexEligible(req.Account)
	var decision codextransport.Decision
	if eligible {
		decision = codextransport.Plan(req.Account.ID, headers, false)
	}
	useRust := decision.Rust
	if req.backgroundFill && req.fillTarget != "" && req.rustTarget != useRust {
		return nil, 0, nil, errOpenAIWSFillTargetChanged
	}
	if (!useRust && (plaintextProxy || cfg == nil || !cfg.Gateway.OpenAIWS.ExactFidelityEnabled)) || req.Account == nil || !req.Account.UsesOpenAICodexProtocol() {
		row := startOpenAIWSDial(ctx, req)
		started := time.Now()
		if eligible {
			codextransport.RecordGo(true)
		}
		conn, status, responseHeaders, err := fallback.Dial(ctx, req.WSURL, headers, req.ProxyURL)
		elapsed := time.Since(started)
		// A successful upgrade after an OAuth endpoint or identity change
		// cannot prove recovery of the requested route. Do not publish the
		// connection or send the admitted turn to a different endpoint.
		if ws, ok := conn.(*coderOpenAIWSClientConn); ok && ws != nil && err == nil && ws.authAttemptChanged &&
			req.Account != nil && req.Account.IsOpenAIOAuth() {
			_ = ws.CloseNow()
			err = &openAIWSHandshakeError{Err: errors.New("websocket upgrade changed the OAuth route"), authAttemptChanged: true}
			processOpenAIWSPool.dial(req.backgroundFill || req.CookieWarmup, false, elapsed)
			row.finish(0, nil, err)
			return nil, 0, nil, err
		}
		if ws, ok := conn.(*coderOpenAIWSClientConn); ok && ws != nil && ws.conn != nil && err == nil && (status == 0 || status == http.StatusSwitchingProtocols) {
			ws.codexEligible = eligible
		}
		processOpenAIWSPool.dial(req.backgroundFill || req.CookieWarmup, conn != nil && err == nil && status < 400, elapsed)
		if conn == nil && err == nil {
			// Keep the caller's existing nil-connection handling. Do not
			// publish a successful handshake without a usable connection.
			row.finish(status, responseHeaders, errOpenAIWSConnClosed)
		} else {
			row.finish(status, responseHeaders, err)
		}
		return conn, status, responseHeaders, err
	}
	ordered, leftover := codexwire.SplitCodexWSHeaders(headers)
	// 未命中模板头（如 x-codex-turn-state 已挪进 client_metadata 后不应再出现；
	// cookie/attestation 等模板外注入头）按出现顺序附在官方头之后。
	ordered = append(ordered, leftover...)
	if openAIWSCompressionDisabled(ctx) {
		// This private context is set only by the Live sideband entry. Its
		// handshake has a distinct header contract from Responses.
		ordered = codexwire.OrderCodexLiveWSHeaders(headers)
	}

	var profile *tlsfingerprint.Profile
	if name := codexWireTLSProfileName(req.Account); name != "none" {
		profile = tlsfingerprint.BuiltinProfile(name)
		if profile == nil {
			profile = tlsfingerprint.BuiltinProfile("rustls")
		}
	}
	if isCodexOAuthAccount(req.Account) {
		var err error
		profile, err = codexwire.WithCodexCustomCA(profile)
		if err != nil {
			return nil, 0, nil, err
		}
	}
	timeout := 15 * time.Second
	if cfg != nil && cfg.Gateway.OpenAIWS.DialTimeoutSeconds > 0 {
		timeout = time.Duration(cfg.Gateway.OpenAIWS.DialTimeoutSeconds) * time.Second
	}
	row := startOpenAIWSDial(ctx, req)
	started := time.Now()
	if eligible {
		if decision.Rust {
			fresh := req.rustFresh && !req.reconnecting && !req.backgroundFill && !req.CookieWarmup && !req.preconnect && req.PreferredConnID == ""
			// Queueing, credential refresh and edge admission share the caller's
			// deadline. Leave time for the worker to report the handshake result
			// before the IPC socket is canceled. Zero selects the IPC default.
			handshake := timeout
			if deadline, ok := ctx.Deadline(); ok {
				remaining := time.Until(deadline)
				margin := min(100*time.Millisecond, remaining/10)
				handshake = min(timeout, remaining-margin)
			}
			conn, upgrade, err := decision.OpenWS(ctx, codextransport.Request{
				URL: req.WSURL, Headers: CodexTransportHeaders(ordered), Proxy: req.ProxyURL,
				TimeoutMS: max(1, handshake.Milliseconds()), Compress: !openAIWSCompressionDisabled(ctx),
			}, fresh)
			if err == nil {
				processOpenAIWSPool.dial(req.backgroundFill || req.CookieWarmup, true, time.Since(started))
				row.finish(http.StatusSwitchingProtocols, upgrade.Headers, nil)
				return conn, 0, upgrade.Headers, nil
			}
			// A rejection is an upstream response. Preserve the existing status-based
			// recovery logic and never reinterpret it as a worker outage.
			if upgrade.Status != 0 || !decision.Fallback(ctx, err, fresh) {
				processOpenAIWSPool.dial(req.backgroundFill || req.CookieWarmup, false, time.Since(started))
				if upgrade.Incomplete {
					// Keep the observed status for diagnostics and Live termination.
					// A prefix cannot authorize refresh, failover, or edge recovery.
					failure := &openAIWSHandshakeError{
						Err:                 fmt.Errorf("incomplete Codex WebSocket rejection (HTTP %d): %w", upgrade.Status, err),
						modelBodyIncomplete: true,
						incompleteStatus:    upgrade.Status,
					}
					row.finish(upgrade.Status, nil, failure)
					return nil, 0, nil, failure
				}
				failure := &openAIWSHandshakeError{Body: upgrade.Body, Err: err}
				row.finish(upgrade.Status, upgrade.Headers, failure)
				return nil, upgrade.Status, upgrade.Headers, failure
			}
		}
		codextransport.RecordGo(true)
	}
	wsConn, res, err := codexwire.DialWS(ctx, req.WSURL, ordered, req.ProxyURL, codexwire.DialOptions{
		DisableCompression: openAIWSCompressionDisabled(ctx),
		TLSProfile:         profile,
		HandshakeTimeout:   timeout,
	})
	processOpenAIWSPool.dial(req.backgroundFill || req.CookieWarmup, err == nil && wsConn != nil, time.Since(started))
	if err != nil {
		status := 0
		respHeaders := http.Header(nil)
		var body []byte
		if res != nil {
			status = res.StatusCode
			respHeaders = res.Headers
			body = res.Body
		}
		failure := &openAIWSHandshakeError{Body: body, Err: err, modelBodyIncomplete: res != nil && res.BodyIncomplete}
		row.finish(status, respHeaders, failure)
		return nil, status, respHeaders, failure
	}
	row.finish(http.StatusSwitchingProtocols, res.Headers, nil)
	return &codexWireClientConn{conn: wsConn, codexEligible: eligible}, 0, res.Headers, nil
}
