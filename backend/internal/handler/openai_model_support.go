package handler

import (
	"crypto/sha256"
	"encoding/json"
	"sync"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/tidwall/gjson"
)

// A scheduler match is only eligibility. Account-specific model recovery
// additionally requires a recent successful, metered response for the exact
// upstream target on the same group, entrance and credential configuration.
type modelSupportCache struct {
	mu     sync.Mutex
	routes map[overloadRoute]map[int64]supportedAccount
}
type supportedAccount struct {
	until       time.Time
	identity    [32]byte
	config      [32]byte
	rate        float64
	accountType string
	passthrough bool
}

func modelSupportProof(a *service.Account) supportedAccount {
	p := supportedAccount{identity: overloadIdentity(a), rate: a.BillingRateMultiplier(), accountType: a.Type, passthrough: a.IsOpenAIPassthroughEnabled()}
	body, err := json.Marshal([]any{a.Credentials, a.ProxyID, service.OpenAIModelUnavailableRoute(a)})
	if err == nil {
		p.config = sha256.Sum256(body)
	}
	return p
}
func (m *modelSupportCache) observe(route overloadRoute, a *service.Account, r *service.OpenAIForwardResult) {
	if route.group <= 0 || r == nil || r.ClientDisconnect || r.ProviderOverloaded || r.OpenAIWSMode || !r.SucceededForScheduling() ||
		r.UpstreamResponseModelConflict || r.UpstreamResponseModel != route.model || (r.UpstreamModel != "" && r.UpstreamModel != route.model) ||
		r.UpstreamEndpoint != "/v1/responses" || r.EstimatedUsage || r.Usage.OutputTokens <= 0 || a.IsOpenAIAgentIdentity() {
		return
	}
	proof := modelSupportProof(a)
	if proof.identity == [32]byte{} || proof.config == [32]byte{} {
		return
	}
	now := time.Now()
	proof.until = now.Add(5 * time.Minute)
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.routes == nil {
		m.routes = make(map[overloadRoute]map[int64]supportedAccount)
	}
	if m.routes[route] == nil {
		if len(m.routes) >= 1024 {
			for k, entries := range m.routes {
				for id, p := range entries {
					if !now.Before(p.until) {
						delete(entries, id)
					}
				}
				if len(entries) == 0 {
					delete(m.routes, k)
				}
			}
			if len(m.routes) >= 1024 {
				return
			}
		}
		m.routes[route] = make(map[int64]supportedAccount)
	}
	entries := m.routes[route]
	if len(entries) >= 64 {
		var oldest int64
		for id, p := range entries {
			if oldest == 0 || p.until.Before(entries[oldest].until) {
				oldest = id
			}
		}
		delete(entries, oldest)
	}
	entries[a.ID] = proof
}

type modelRetryPlan struct {
	route   overloadRoute
	allowed map[int64]supportedAccount
}

func (p *modelRetryPlan) allowedAccount(route overloadRoute, a *service.Account) bool {
	if p == nil {
		return true
	}
	proof, ok := p.allowed[a.ID]
	if !ok || route != p.route || !time.Now().Before(proof.until) {
		return false
	}
	proof.until = time.Time{}
	return proof == modelSupportProof(a)
}

func (m *modelSupportCache) plan(route overloadRoute, a *service.Account, body []byte) *modelRetryPlan {
	primary := modelSupportProof(a)
	m.mu.Lock()
	delete(m.routes[route], a.ID)
	p := &modelRetryPlan{route: route, allowed: make(map[int64]supportedAccount)}
	for id, e := range m.routes[route] {
		if time.Now().Before(e.until) && primary.identity != [32]byte{} && e.identity != primary.identity && e.rate == primary.rate &&
			e.accountType == primary.accountType && e.passthrough == primary.passthrough {
			p.allowed[id] = e
		}
	}
	m.mu.Unlock()
	if len(p.allowed) == 0 || !service.OpenAIModelRetryInputUnambiguous(body) || !service.OpenAIContinuationMaySwitchAccount(body) {
		return nil
	}
	root := gjson.ParseBytes(body)
	for _, k := range []string{"tools", "tool_choice", "functions", "function_call", "previous_response_id", "conversation", "prompt", "background"} {
		if root.Get(k).Exists() {
			return nil
		}
	}
	// Accept only complete plain text. Never reconstruct hidden state, truncate
	// tool history or infer that a continuation must be independent.
	input, messages := root.Get("input"), root.Get("messages")
	if input.Exists() == messages.Exists() {
		return nil
	}
	switch route.protocol {
	case "messages":
		// API-key compatibility can insert a stored previous_response_id or
		// trim the history. The client envelope cannot certify that request.
		if !a.UsesOpenAICodexProtocol() || !messages.IsArray() {
			return nil
		}
		input = messages
	case "chat":
		if messages.Exists() {
			if !messages.IsArray() {
				return nil
			}
			input = messages
		}
	case "responses":
		if !input.Exists() {
			return nil
		}
	default:
		return nil
	}
	if input.Type == gjson.String && input.Str != "" {
		return p
	}
	if !input.IsArray() || !input.Get("0").Exists() {
		return nil
	}
	for _, row := range input.Array() {
		if !row.IsObject() || row.Get("content").Type != gjson.String {
			return nil
		}
		switch row.Get("role").Str {
		case "user", "system", "developer", "assistant":
		default:
			return nil
		}
		for k, v := range row.Map() {
			if k != "role" && k != "content" && !(k == "type" && v.Str == "message") {
				return nil
			}
		}
	}
	return p
}
