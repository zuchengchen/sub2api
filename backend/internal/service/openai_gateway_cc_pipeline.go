package service

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/apicompat"
	"github.com/Wei-Shaw/sub2api/internal/pkg/logger"
	"github.com/Wei-Shaw/sub2api/internal/util/responseheaders"
	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
	"go.uber.org/zap"
)

// 本文件收敛三个 CC（Chat Completions）forwarder 之间重复的 HTTP 管线与 SSE
// 循环骨架（PR #3802 遗留项）：
//
//   - forwardAsRawChatCompletions          （原生 CC 直转）
//   - forwardResponsesViaRawChatCompletions（/v1/responses → CC 回退）
//   - forwardAnthropicViaRawChatCompletions（/v1/messages → CC 回退）
//
// 以及 messages / chat_completions 两条 Responses 主路径中逐字相同的错误处理块。
// 所有 helper 都是对既有内联代码的等价提取，不改变任何行为；各路径的差异
// （GLM effort 归一化、fast policy、Grok 分支、ClientDisconnect 语义等）仍留在
// 调用方，属于有意保留的行为差异，不在此强行统一。

// flushBeforeUpstreamRead 在扫描器向上游读取新数据之前调用 flush。
//
// bufio.Scanner 只在缓冲里没有完整行时才调用 Read，所以 flush 恰好发生在
// "要等上游下一批数据"之前：已经到达的行不会被延后写给客户端，而同一次读取里
// 到达的多行（data 行与事件间空行、一次到达的多个事件）合并成一次 flush，
// 不再每行一次写系统调用。
type flushBeforeUpstreamRead struct {
	r     io.Reader
	flush func()
}

func (f *flushBeforeUpstreamRead) Read(p []byte) (int, error) {
	f.flush()
	return f.r.Read(p)
}

// newUpstreamSSEScanner 构造读取上游 SSE 流的行扫描器，按配置放大单行上限。
func (s *OpenAIGatewayService) newUpstreamSSEScanner(r io.Reader, headers ...http.Header) *bufio.Scanner {
	scanner := bufio.NewScanner(r)
	maxLineSize := defaultMaxLineSize
	if s.cfg != nil && s.cfg.Gateway.MaxLineSize > 0 {
		maxLineSize = s.cfg.Gateway.MaxLineSize
	}
	scanner.Buffer(make([]byte, 0, 64*1024), maxLineSize)
	var split bufio.SplitFunc
	if len(headers) > 0 {
		split = openAIResponsesJSONFailureSplit(headers[0], maxLineSize, bufio.ScanLines)
	}
	scanner.Split(newBoundedSSESplit(s.cfg, maxLineSize, split))
	return scanner
}

// newStreamHeaderWriter 返回幂等的 SSE 响应头写入闭包：首次调用时透传过滤后的
// 上游响应头并写入标准 SSE 头 + 200 状态码，后续调用为 no-op。延迟到首个事件
// 写出前才提交响应头，使上游早期失败仍可改走 failover 或非流式错误响应。
func (s *OpenAIGatewayService) newStreamHeaderWriter(c *gin.Context, upstream http.Header) func() {
	headersWritten := false
	return func() {
		if headersWritten {
			return
		}
		headersWritten = true
		if s.responseHeaderFilter != nil {
			responseheaders.WriteFilteredHeaders(c.Writer.Header(), upstream, s.responseHeaderFilter)
		}
		c.Writer.Header().Set("Content-Type", "text/event-stream")
		c.Writer.Header().Set("Cache-Control", "no-cache")
		c.Writer.Header().Set("Connection", "keep-alive")
		c.Writer.Header().Set("X-Accel-Buffering", "no")
		c.Writer.WriteHeader(http.StatusOK)
	}
}

// readOpenAIUpstreamError 读取上游错误体并把 resp.Body 回卷为可重读的副本
// （下游 handleXxxErrorResponse 需要再次读取），返回原始错误体与脱敏后的
// 上游错误消息。
func (s *OpenAIGatewayService) readOpenAIUpstreamError(resp *http.Response) ([]byte, string) {
	respBody, upstreamMsg, _ := s.readOpenAIUpstreamErrorWithCompleteness(resp)
	return respBody, upstreamMsg
}

func (s *OpenAIGatewayService) readOpenAIUpstreamErrorWithCompleteness(resp *http.Response) ([]byte, string, bool) {
	limit := openAIUpstreamErrorBodyReadLimitForConfig(nil)
	if s != nil {
		limit = openAIUpstreamErrorBodyReadLimitForConfig(s.cfg)
	}
	respBody, readErr := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	complete := readErr == nil && int64(len(respBody)) <= limit
	if !complete {
		markOpenAIModelUnverifiedResponse(resp)
	} else {
		s.observeLiteralOpenAIHTTPModelMessage(resp, respBody)
	}
	if int64(len(respBody)) > limit {
		respBody = respBody[:limit]
	}
	_ = resp.Body.Close()
	resp.Body = io.NopCloser(bytes.NewReader(respBody))

	upstreamMsg := strings.TrimSpace(extractUpstreamErrorMessage(respBody))
	upstreamMsg = sanitizeUpstreamErrorMessage(upstreamMsg)
	return respBody, upstreamMsg, complete
}

// failoverOpenAIUpstreamHTTPError 对 >=400 的上游响应做 failover 判定：命中时
// 记录 ops 事件、执行账号级错误处置并返回 *UpstreamFailoverError；未命中返回
// nil，调用方继续走各自端点格式的非 failover 错误处理链。
func (s *OpenAIGatewayService) failoverOpenAIUpstreamHTTPError(
	ctx context.Context,
	c *gin.Context,
	account *Account,
	resp *http.Response,
	respBody []byte,
	upstreamMsg string,
	upstreamModel string,
) *UpstreamFailoverError {
	inference401 := s.recordOpenAIInferenceHTTPUnauthorized(ctx, resp, respBody)
	shouldFailover := s.shouldFailoverOpenAIUpstreamResponse(account, resp.StatusCode, upstreamMsg, respBody)
	if (account == nil || account.Platform != PlatformGrok) && isOpenAIRequestScopedModelError(resp.StatusCode, respBody) {
		return nil
	}
	tempUnscheduled := false
	siwcUnauthorized := account.IsSIWCEnabled() && resp.StatusCode == http.StatusUnauthorized
	if !inference401 && !siwcUnauthorized && c != nil && account != nil && account.Platform != PlatformGrok && !shouldFailover && !IsResponseCommitted(c) && s.rateLimitService != nil {
		stateCtx, cancelState := openAIAccountStateContext(ctx)
		tempUnscheduled = s.rateLimitService.CheckErrorPolicy(stateCtx, account, resp.StatusCode, respBody, upstreamModel) == ErrorPolicyTempUnscheduled
		cancelState()
		shouldFailover = tempUnscheduled
	}
	if account != nil && account.Platform == PlatformGrok {
		shouldFailover = s.shouldFailoverGrokUpstreamError(resp.StatusCode, respBody)
	}
	if account != nil && account.Platform == PlatformGrok {
		s.handleGrokAccountUpstreamError(ctx, account, resp.StatusCode, resp.Header, respBody)
	}
	if !shouldFailover {
		return nil
	}
	upstreamDetail := ""
	if s.cfg != nil && s.cfg.Gateway.LogUpstreamErrorBody {
		maxBytes := s.cfg.Gateway.LogUpstreamErrorBodyMaxBytes
		if maxBytes <= 0 {
			maxBytes = 2048
		}
		upstreamDetail = truncateString(string(respBody), maxBytes)
	}
	appendOpsUpstreamError(c, OpsUpstreamErrorEvent{
		ProxyID:            opsUpstreamProxyID(account),
		ProxyName:          opsUpstreamProxyName(account),
		Platform:           account.Platform,
		AccountID:          account.ID,
		AccountName:        account.Name,
		UpstreamStatusCode: resp.StatusCode,
		Billing:            openAIHTTPOverloadEvidence(account, respBody).diagnostic(false),
		UpstreamRequestID:  resp.Header.Get("x-request-id"),
		Kind:               "failover",
		Message:            upstreamMsg,
		Detail:             upstreamDetail,
	})
	shouldDisable := tempUnscheduled || inference401
	if account.Platform != PlatformGrok && !shouldDisable {
		shouldDisable = s.handleOpenAIHTTPAccountUpstreamError(ctx, account, resp, respBody, upstreamModel)
	}
	return s.newOpenAIAccountFailoverError(
		account,
		resp.StatusCode,
		resp.Header,
		respBody,
		upstreamMsg,
		shouldDisable,
		!shouldDisable && account.IsPoolMode() && (account.IsPoolModeRetryableStatus(resp.StatusCode) || isOpenAITransientProcessingError(resp.StatusCode, upstreamMsg, respBody)),
	)
}

// openAIChatCompletionsTargetURL 解析账号的（非 Grok）Chat Completions 上游端点。
func (s *OpenAIGatewayService) openAIChatCompletionsTargetURL(account *Account) (string, error) {
	baseURL := account.GetOpenAIBaseURL()
	if baseURL == "" {
		if account.IsMultiProtocolAPIKey() {
			// 多协议网关缺 base 时必须显式失败：回落官方域名会把第三方 key
			// 明文发到 api.openai.com。
			return "", fmt.Errorf("account %d has no openai base url", account.ID)
		}
		baseURL = "https://api.openai.com"
	}
	validatedURL, err := s.validateUpstreamBaseURL(baseURL)
	if err != nil {
		return "", fmt.Errorf("invalid base_url: %w", err)
	}
	return buildOpenAIChatCompletionsURL(validatedURL), nil
}

// resolveCCFallbackTarget 解析两条 CC 回退路径共用的账号凭证与上游端点
// （回退路径仅面向 APIKey 账号，凭证恒为 openai api_key）。
func (s *OpenAIGatewayService) resolveCCFallbackTarget(account *Account) (apiKey string, targetURL string, err error) {
	apiKey = strings.TrimSpace(account.GetOpenAIProtocolAPIKey())
	if apiKey == "" {
		return "", "", fmt.Errorf("account %d missing api_key", account.ID)
	}
	targetURL, err = s.openAIChatCompletionsTargetURL(account)
	if err != nil {
		return "", "", err
	}
	return apiKey, targetURL, nil
}

// Responses and Messages conversion can drop client cache hints. Keep the
// input and its already converted Chat view available until the upstream
// endpoint is known. These hints affect only the public prompt_cache_key.
type rawChatPromptCacheInput struct {
	body      []byte
	chat      *apicompat.ChatCompletionsRequest
	anthropic *apicompat.AnthropicRequest
}

func (input rawChatPromptCacheInput) apply(c *gin.Context, account *Account, targetURL string, outbound []byte) ([]byte, error) {
	if !account.IsOpenAIApiKey() || !isOfficialOpenAIModelsBaseURL(targetURL) {
		return outbound, nil
	}
	model := parseRawJSONView(outbound).Get("model").String()
	if !supportsOpenAIChatPromptCacheKey(model) {
		return outbound, nil
	}
	var key string
	if supplied := parseRawJSONView(input.body).Get("prompt_cache_key"); supplied.Exists() {
		// Direct Chat already forwards the field verbatim, including values
		// the upstream may wish to reject. Restore valid keys after conversion.
		if input.chat == nil || supplied.Type != gjson.String || strings.TrimSpace(supplied.Str) == "" {
			return outbound, nil
		}
		key = supplied.Str
	} else {
		keyID := getAPIKeyIDFromContext(c)
		if keyID <= 0 {
			return outbound, nil
		}
		seed := explicitOpenAIHeaderSessionID(c)
		if seed == "" {
			seed = promptCacheKeyFromAnthropicMetadataSession(input.anthropic)
		}
		if seed == "" {
			chat := input.chat
			if chat == nil {
				chat = &apicompat.ChatCompletionsRequest{}
				if err := json.Unmarshal(input.body, chat); err != nil {
					return outbound, nil
				}
			}
			seed = deriveCompatPromptCacheKey(chat, model)
		}
		if seed == "" {
			return outbound, nil
		}
		key = isolateOpenAISessionID(keyID, seed)
	}
	return sjson.SetBytes(outbound, "prompt_cache_key", key)
}

// sendCCUpstreamRequest 构建并发送 CC 上游请求：分离的上游 context、OpenAI HTTP
// profile、标准头（含流式 Accept 切换）、客户端 header 白名单透传、自定义 UA 与
// 账号级 header 覆写，最后经代理发出。传输层失败（DNS/TCP/TLS，无 HTTP 响应）
// 统一由 handleOpenAIUpstreamTransportError 归一为 failover。
//
// userAgent 为空时保留默认 UA；Grok 的默认 UA 兜底由调用方解析后传入。
func (s *OpenAIGatewayService) sendCCUpstreamRequest(
	ctx context.Context,
	c *gin.Context,
	account *Account,
	targetURL string,
	body []byte,
	stream bool,
	bearerToken string,
	userAgent string,
	grokCacheIdentity string,
	cacheInput rawChatPromptCacheInput,
) (*http.Response, error) {
	body, err := cacheInput.apply(c, account, targetURL, body)
	if err != nil {
		return nil, fmt.Errorf("set Chat prompt cache key: %w", err)
	}
	// DeepSeek thinking mode 要求历史 assistant 回传 reasoning_content。
	// Responses→CC 回退在加密-only / 缺 reasoning item 且缓存未命中时会漏掉该
	// 字段，上游 400 "The `reasoning_content` in the thinking mode must be
	// passed back to the API"。在共用出站点补空格占位，真实明文不覆盖。
	body = ensureDeepSeekChatReasoningPlaceholders(account, body)
	// Ollama Cloud 请求期定价预检（raw CC 出站）：未定价模型在任何上游 I/O 之前
	// 显式 400，且 400 已由 helper 写出。非 failover 错误 ⇒ 不换号、不写账号处置。
	if err := s.enforceOllamaCloudRequestPricingPreflight(ctx, c, account, body); err != nil {
		return nil, err
	}
	upstreamCtx, releaseUpstreamCtx := detachUpstreamContext(ctx)
	upstreamReq, err := http.NewRequestWithContext(upstreamCtx, http.MethodPost, targetURL, bytes.NewReader(body))
	releaseUpstreamCtx()
	if err != nil {
		return nil, fmt.Errorf("build upstream request: %w", err)
	}
	// 记录本次实际选择的协议端点，供错误日志和用量日志在没有
	// OpenAIForwardResult（例如 503/传输失败）时使用。每次发送都覆盖，
	// 避免 Gin context 在账号 failover 尝试之间残留旧端点。
	SetActualOpenAIUpstreamEndpoint(c, "/v1/chat/completions")
	upstreamReq = upstreamReq.WithContext(WithHTTPUpstreamProfile(upstreamReq.Context(), HTTPUpstreamProfileOpenAI))
	upstreamReq.Header.Set("Content-Type", "application/json")
	upstreamReq.Header.Set("Authorization", "Bearer "+bearerToken)
	if stream {
		upstreamReq.Header.Set("Accept", "text/event-stream")
	} else {
		upstreamReq.Header.Set("Accept", "application/json")
	}

	// 透传白名单中的客户端 header。详见 openaiCCRawAllowedHeaders 的设计说明。
	copyAllowedOpenAIClientHeaders(upstreamReq.Header, c.Request.Header, openaiCCRawAllowedHeaders, account)
	rewriteClaudeClientUAForCustomOpenAIHop(upstreamReq.Header, account)
	if userAgent != "" {
		upstreamReq.Header.Set("user-agent", userAgent)
	}

	if account.Platform == PlatformGrok {
		if account.IsGrokOAuth() {
			applyGrokCLIHeaders(upstreamReq.Header)
		}
		applyGrokCacheHeaders(upstreamReq.Header, grokCacheIdentity)
	}
	// 官方 OpenCode / Command Code 上游收敛为规范客户端 UA：客户端透传的编程库
	// UA 会命中其前置 Cloudflare bot 拦截（CF 1010/403），并被计入账号 403 strike。
	applyOpenCodeUpstreamUserAgent(account, targetURL, upstreamReq.Header)
	applyOpenAIChatSessionIDHeader(c, account, upstreamReq.Header, body)

	// 账号级请求头覆写：放在所有内置默认头（含 Grok CLI 身份头）之后应用，
	// 使配置值获得除共享传输层强制头之外的最高优先级。
	account.ApplyHeaderOverrides(upstreamReq.Context(), upstreamReq.Header)
	applyOpenCodeSessionHeader(c, account, targetURL, upstreamReq.Header, body)

	proxyURL := ""
	if account.ProxyID != nil && account.Proxy != nil {
		proxyURL = account.Proxy.URL()
	}
	upstreamModel := gjson.GetBytes(body, "model").Str
	SetOpsUpstreamRequestTarget(c, upstreamReq, upstreamModel)
	resp, err := s.doOpenAIInferenceUpstream(upstreamReq, proxyURL, account, upstreamModel)
	if err != nil {
		return nil, s.handleOpenAIUpstreamTransportError(ctx, c, account, err, false)
	}
	return resp, nil
}

// ccStreamScanState 是 scanCCStream 返回的读取状态快照。
type ccStreamScanState struct {
	Billing openAIOverloadBilling
	// Usage 为 include_usage chunk 中最近一次出现的用量（上游可能重复发送，
	// 总是保留最新值）；终态事件中的用量由调用方在 finalize 阶段自行覆盖。
	Usage OpenAIUsage
	// FirstTokenMs 为首个实际输出 chunk（排除 usage-only chunk）的到达时延。
	FirstTokenMs *int
	// SawDone 表示上游发出了 [DONE] 哨兵。
	SawDone bool
	// Err 为流内过载或 scanner 读错误。调用方必须跳过成功终态，
	// 分别处理过载结算和普通上游截断。
	Err error
}

// scanCCStream 驱动两条 CC 回退路径共享的 SSE 读循环：提取 data 行、在 [DONE]
// 哨兵处停止、保留最新 usage、记录首 token 时延，并把每个解析成功的 chunk 交给
// emit 回调做各自的协议转换与写出。读错误按既有约定过滤 context 取消类噪声后
// 记入 Warn 日志。account 与 upstreamModel 用于在解析成 chunk 之前对原始 SSE 行
// 做 Ollama Cloud DeepSeek reasoning 归一化（未命中时字节级透传，语义等同不挂）。
func (s *OpenAIGatewayService) scanCCStream(
	c *gin.Context,
	resp *http.Response,
	account *Account,
	upstreamModel string,
	logPrefix string,
	requestID string,
	startTime time.Time,
	emit func(*apicompat.ChatCompletionsChunk),
) ccStreamScanState {
	var st ccStreamScanState
	var terminal openAIRawStreamTerminalState

	billing := ccOverloadFailure{openAIOverloadBilling: newOpenAIOverloadBilling(account)}
	scanner := s.newUpstreamSSEScanner(resp.Body, billing.scannerHeaders(resp.Header))
	for scanner.Scan() {
		line := scanner.Text()
		// Ollama Cloud DeepSeek 出站：在解析成 chunk 之前把 reasoning/thinking 归一化
		// 成 reasoning_content，让协议转换器看到与官方 DeepSeek 完全一致的形态。
		line = applyRawChatCompletionsReasoningCompatSSELine(account, upstreamModel, line)
		payload, ok := extractOpenAISSEDataLine(line)
		if !ok {
			continue
		}
		payload = strings.TrimSpace(payload)
		if payload == "" {
			continue
		}
		terminal.ObserveDataLine(payload)
		if payload == "[DONE]" {
			st.SawDone = true
			break
		}
		// 观察上游 CC chunk 回显的 model / service_tier（计费以回显为准）。
		// CC chunk 无 type 字段，按 untyped payload 观察（上游约束：只有终止
		// 事件与无类型 body 报告实际处理档位）。
		if observer := upstreamResponseModelObserverFromContext(c); observer != nil {
			observer.ObserveOpenAI([]byte(payload), "")
		}

		if billing.observeChunk(payload) {
			billing.drainUsage(scanner, resp.Body)
			st.Err = &billing
			return st
		}
		if u := extractCCStreamUsage(payload); u != nil {
			st.Usage = *u
		}

		var chunk apicompat.ChatCompletionsChunk
		if err := json.Unmarshal([]byte(payload), &chunk); err != nil {
			logger.L().Warn(logPrefix+": failed to parse chat stream chunk",
				zap.Error(err),
				zap.String("request_id", requestID),
			)
			continue
		}
		if st.FirstTokenMs == nil && (billing.effectiveOutput || (!billing.enabled && !isOpenAIChatUsageOnlyStreamChunk(payload) && chatChunkStartsResponsesOutput(&chunk))) {
			ms := int(time.Since(startTime).Milliseconds())
			st.FirstTokenMs = &ms
		}
		emit(&chunk)
	}

	if err := scanner.Err(); err != nil {
		if !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
			logger.L().Warn(logPrefix+": stream read error",
				zap.Error(err),
				zap.String("request_id", requestID),
			)
		}
		st.Err = err
	} else if billing.enabled && terminal.IsTruncated(false) {
		st.Err = ErrOpenAIUpstreamStreamTruncated
	}
	if st.Err != nil {
		st.Billing = billing.openAIOverloadBilling
	}
	return st
}

// logCCStreamMissingDoneSentinel 记录"上游未发 [DONE] 哨兵即结束"的 debug 日志。
func logCCStreamMissingDoneSentinel(logPrefix, requestID string) {
	logger.L().Debug(logPrefix+": upstream stream ended without done sentinel",
		zap.String("request_id", requestID),
	)
}

// readCCUpstreamJSONResponse 读取并解析 CC 非流式 JSON 响应，失败时以调用方
// 端点格式回写错误；成功时顺带提取 usage。account 与 upstreamModel 用于在解析
// 成结构体之前对原始响应体做 Ollama Cloud DeepSeek reasoning 归一化（未命中时
// 字节级透传，语义等同不挂）。
func (s *OpenAIGatewayService) readCCUpstreamJSONResponse(
	c *gin.Context,
	resp *http.Response,
	account *Account,
	upstreamModel string,
	writeError compatErrorWriter,
) (*apicompat.ChatCompletionsResponse, OpenAIUsage, error) {
	respBody, err := ReadUpstreamResponseBody(resp.Body, s.cfg, c, openAITooLargeError)
	if err != nil {
		if !errors.Is(err, ErrUpstreamResponseBodyTooLarge) {
			writeError(c, http.StatusBadGateway, "api_error", "Failed to read upstream response")
		}
		return nil, OpenAIUsage{}, fmt.Errorf("read upstream body: %w", err)
	}

	if failure := ccJSONOverload(account, respBody); failure != nil {
		if observer := upstreamResponseModelObserverFromContext(c); observer != nil {
			observer.ObserveOpenAI(respBody, "")
		}
		return nil, OpenAIUsage{}, failure
	}
	// Ollama Cloud DeepSeek 出站：在解析成结构体之前把 message/delta 里的
	// reasoning/thinking 归一化成 reasoning_content，让协议转换器看到与官方
	// DeepSeek 完全一致的形态。
	respBody = applyRawChatCompletionsReasoningCompatResponse(account, upstreamModel, respBody)

	var ccResp apicompat.ChatCompletionsResponse
	if err := json.Unmarshal(respBody, &ccResp); err != nil {
		writeError(c, http.StatusBadGateway, "api_error", "Failed to parse upstream response")
		return nil, OpenAIUsage{}, fmt.Errorf("parse chat completions response: %w", err)
	}
	// 观察上游 CC JSON 回显的 model / service_tier（计费以回显为准）。
	// CC JSON 无 type 字段，按 untyped payload 观察（上游约束）。
	if observer := upstreamResponseModelObserverFromContext(c); observer != nil {
		observer.ObserveOpenAI(respBody, "")
	}

	usage := OpenAIUsage{}
	if parsed, ok := extractOpenAIUsageFromJSONBytes(respBody); ok {
		usage = parsed
	}
	return &ccResp, usage, nil
}

// writeOpenAIResponsesFallbackError 以 /v1/responses 回退路径的既有错误格式回写
// （裸 error 对象；不调用 MarkResponseCommitted，与原内联写法保持一致）。
func writeOpenAIResponsesFallbackError(c *gin.Context, statusCode int, errType, message string) {
	MarkResponseCommitted(c)
	c.JSON(statusCode, gin.H{
		"error": gin.H{
			"type":    errType,
			"message": message,
		},
	})
}

// ccOverloadFailure carries only the settlement evidence, never the provider's
// raw error message. The typed Chat decoders have no error field, so both
// converted routes must intercept a 200 rejection before decoding choices.
type ccOverloadFailure struct {
	openAIOverloadBilling
	responseID string
}

func (*ccOverloadFailure) Error() string { return "upstream chat response overloaded" }

func (b *ccOverloadFailure) scannerHeaders(headers http.Header) http.Header {
	// Opt into JSON-on-stream error detection only for eligible accounts.
	if !b.enabled {
		return nil
	}
	return headers
}

func ccJSONOverload(account *Account, body []byte) *ccOverloadFailure {
	billing := openAIHTTPOverloadEvidence(account, body)
	if billing == nil {
		return nil
	}
	return &ccOverloadFailure{openAIOverloadBilling: *billing, responseID: firstNonEmpty(gjson.GetBytes(body, "response.id").Str, gjson.GetBytes(body, "id").Str)}
}

// Keep progressive usage independent of the successful Chat decoder. Even an
// invalid usage counter can prevent that decoder from accepting an error frame.
func (b *ccOverloadFailure) observeChunk(payload string) bool {
	if !b.enabled {
		return false
	}
	if !gjson.Valid(payload) {
		b.uncertain = true
	}
	// Process the choices before an error on this very frame ends the scan.
	if !b.effectiveOutput {
		b.effectiveOutput = openAIRawChatEffectiveOutput(payload)
	}
	escaped := strings.Contains(payload, `\u`)
	if escaped || strings.Contains(payload, `"error"`) || strings.Contains(payload, `"code"`) || strings.Contains(payload, `"message"`) {
		b.observe([]byte(payload), "error")
		if b.overloaded {
			b.responseID = firstNonEmpty(gjson.Get(payload, "response.id").Str, gjson.Get(payload, "id").Str, b.responseID)
			return true
		}
	} else if strings.Contains(payload, `"usage"`) {
		// Chat reports usage at the top level. Ignore echoed data.usage.
		b.observeUsage([]byte(payload), "error")
	}
	return false
}

// Some providers send the final usage-only chunk after the error. Drain until
// [DONE] or a short deadline, without exposing further bytes to the client or
// allowing the conversion state machines to synthesize successful terminals.
func (b *ccOverloadFailure) drainUsage(scanner *bufio.Scanner, body io.ReadCloser) {
	closed := make(chan struct{})
	timer := time.AfterFunc(openAIWSErrorSettlementTimeout, func() {
		defer close(closed)
		_ = body.Close()
	})
	defer func() {
		if !timer.Stop() {
			<-closed
		}
	}()
	for scanner.Scan() {
		payload, ok := extractOpenAISSEDataLine(scanner.Text())
		if !ok {
			continue
		}
		payload = strings.TrimSpace(payload)
		if payload == "[DONE]" {
			break
		}
		if strings.Contains(payload, `"usage"`) || strings.Contains(payload, `\u`) {
			b.observeUsage([]byte(payload), "error")
		}
	}
}

func (s *OpenAIGatewayService) finishCCOverload(
	c *gin.Context,
	resp *http.Response,
	account *Account,
	failure *ccOverloadFailure,
	protocol string,
	partial *OpenAIForwardResult,
	state *apicompat.ChatCompletionsToResponsesStreamState,
) (*OpenAIForwardResult, error) {
	const message = "Upstream is overloaded"
	const status = http.StatusServiceUnavailable
	requestID := resp.Header.Get("x-request-id")
	// Log only known fields even when verbose upstream diagnostics are enabled.
	s.recordOpenAIStreamBillingError(c, account, false, requestID, "http_error", []byte(`{"error":{"code":"server_is_overloaded"}}`), message, failure.diagnostic(false))
	MarkResponseCommitted(c)
	if partial.Stream {
		MarkOpsStreamFailure(c, "upstream_error", "server_is_overloaded", message, status)
		if !partial.ClientDisconnect {
			StopOpenAICompactSSEKeepaliveCommitted(c)
			if !c.Writer.Written() {
				s.newStreamHeaderWriter(c, resp.Header)()
			}
			var frame string
			switch protocol {
			case openAIModelErrorMessages:
				frame = buildAnthropicStreamErrorSSE("overloaded_error", message)
			case openAIModelErrorResponses:
				// Continue the response ID and sequence already seen by the client.
				frame, _ = apicompat.ResponsesEventToSSE(apicompat.ResponsesStreamEvent{
					Type: "response.failed", SequenceNumber: state.SequenceNumber,
					Response: &apicompat.ResponsesResponse{
						ID: state.ResponseID, Object: "response", CreatedAt: state.Created, Model: state.Model,
						Status: "failed", Output: []apicompat.ResponsesOutput{},
						Error: &apicompat.ResponsesError{Code: openAICapacityShedRetryableClientCode, Message: message},
					},
				})
			default:
				data, _ := json.Marshal(gin.H{"error": gin.H{"code": openAICapacityShedRetryableClientCode, "type": "upstream_error", "message": message}})
				frame = "data: " + string(data) + "\n\n"
			}
			if _, err := c.Writer.WriteString(frame); err != nil {
				partial.ClientDisconnect = true
			} else {
				c.Writer.Flush()
			}
		}
	} else {
		switch protocol {
		case openAIModelErrorMessages:
			writeAnthropicCompatError(c, status, "overloaded_error", message)
		case openAIModelErrorResponses:
			writeOpenAIResponsesErrorJSON(c, status, gin.H{"error": gin.H{"type": "upstream_error", "message": message}})
		default:
			writeChatCompletionsCompatError(c, status, "upstream_error", message)
		}
	}
	if failure.skipEstimate() {
		return nil, failure
	}
	partial.RequestID, partial.ResponseID = firstNonEmpty(requestID, failure.responseID), failure.responseID
	partial.UpstreamResponseModel = observedUpstreamResponseModel(c)
	partial.UpstreamResponseModelConflict = observedUpstreamResponseModelConflict(c)
	partial.UpstreamResponseServiceTier = observedUpstreamResponseServiceTier(c)
	partial.ServiceTier = resolvedOpenAIUpstreamServiceTier(c, partial.ServiceTier)
	partial.UpstreamEndpoint, partial.UpstreamTerminalEvent = grokChatRawEndpoint, "response.failed"
	partial.ResponseHeaders, partial.UpstreamHeaders = cloneHeader(resp.Header), cloneHeader(resp.Header)
	partial.Usage = failure.metered
	return partial, failure
}
