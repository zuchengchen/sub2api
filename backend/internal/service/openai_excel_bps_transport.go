package service

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/service/basispoints"
	"github.com/tidwall/gjson"
)

var errManagedBPSRoute = errors.New("managed Excel BPS route unavailable")

func (s *OpenAIGatewayService) doManagedBPSRequest(req *http.Request, account *Account, token, model string) (*http.Response, error) {
	if req == nil || req.URL == nil || req.Method != http.MethodPost || !isManagedBPSConnection(account) {
		return nil, errManagedBPSRoute
	}
	target := req.URL.String()
	if (target != basispoints.ResponsesURL && target != basispoints.AttachmentsURL) || (req.Host != "" && req.Host != "bps.openai.com") {
		return nil, errManagedBPSRoute
	}
	if token == "" || token != strings.TrimSpace(account.GetCredential("access_token")) || req.Header.Get("Authorization") != "Bearer "+token {
		return nil, errManagedBPSRoute
	}
	if err := account.ValidateInitialProxy(); err != nil {
		return nil, errManagedBPSRoute
	}
	var proxyURL string
	if account.ProxyID != nil {
		if account.Proxy == nil || account.Proxy.ID != *account.ProxyID || !account.Proxy.IsActive() || account.Proxy.IsExpired(time.Now()) {
			return nil, errManagedBPSRoute
		}
		proxyURL = account.Proxy.URL()
		if proxyURL == "" {
			return nil, errManagedBPSRoute
		}
	} else if account.Proxy != nil {
		return nil, errManagedBPSRoute
	}
	ctx := req.Context()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := checkOpenAIModelRetry(ctx, model, true); err != nil {
		return nil, err
	}
	if err := beginOpenAIRecoverySend(ctx); err != nil {
		return nil, err
	}
	// The normal BPS path uses HTTP/2 and explicit progress timeout handling.
	// The long-stream profile keeps this separate from Codex request retries.
	req = req.WithContext(WithHTTPUpstreamRedirectsDisabled(WithHTTPUpstreamProfile(ctx, HTTPUpstreamProfileLongStream)))
	if err := s.fenceAuthConnectionEgress(req.Context(), req, account); err != nil {
		return nil, err
	}
	resp, err := s.httpUpstream.Do(req, proxyURL, account.ID, account.Concurrency)
	if err != nil {
		if resp != nil && resp.Body != nil {
			_ = resp.Body.Close()
		}
		return nil, err
	}
	if resp == nil || resp.Body == nil {
		return nil, errors.New("Excel BPS response unavailable")
	}
	return resp, nil
}

func (s *OpenAIGatewayService) sendManagedBPSResponse(ctx context.Context, account *Account, body []byte, token, accountID, model string) (*http.Response, error) {
	req, err := newExcelBPSRequest(ctx, body, token, accountID)
	if err != nil {
		return nil, err
	}
	resp, err := s.doManagedBPSRequest(req, account, token, model)
	if err == nil && resp.StatusCode >= http.StatusOK && resp.StatusCode < http.StatusMultipleChoices {
		resp.Body = basispoints.WithProgressTimeout(ctx, resp.Body, 120*time.Second)
	}
	return resp, err
}

func (s *OpenAIGatewayService) streamManagedBPSResponse(ctx context.Context, body io.ReadCloser, bridge *basispoints.Bridge, account *Account, upstreamBody []byte, token, accountID, model string) io.ReadCloser {
	// The bridge executes its repair callbacks serially, retaining the latest
	// corrected body for subsequent repair turns.
	repairBody := upstreamBody
	sendCorrection := func(ctx context.Context, wire []byte) (io.ReadCloser, error) {
		resp, err := s.sendManagedBPSResponse(ctx, account, wire, token, accountID, model)
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			return nil, errors.New("Excel BPS correction connection failed")
		}
		if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
			raw, _ := io.ReadAll(io.LimitReader(resp.Body, 512<<10))
			_ = resp.Body.Close()
			s.recordManagedBPSError(ctx, account, resp.StatusCode, resp.Header, raw, "")
			return nil, fmt.Errorf("Excel BPS correction returned HTTP %d", resp.StatusCode)
		}
		s.UpdateCodexUsageSnapshotFromHeaders(ctx, account.ID, resp.Header)
		return resp.Body, nil
	}
	return bridge.StreamWithRepairs(ctx, body, func(ctx context.Context, failed map[string]any, validation error) (map[string]any, error) {
		corrected, err := basispoints.BuildToolRepairRequest(repairBody, failed, validation)
		if err != nil {
			return nil, err
		}
		correction, err := sendCorrection(ctx, corrected)
		if err != nil {
			return nil, err
		}
		defer func() { _ = correction.Close() }()
		stop := context.AfterFunc(ctx, func() { _ = correction.Close() })
		defer stop()
		repairBody = corrected
		return basispoints.ReadToolRepairResponse(correction)
	}, func(ctx context.Context) (io.ReadCloser, error) {
		corrected, err := basispoints.RepairRequest(repairBody)
		if err != nil {
			return nil, err
		}
		return sendCorrection(ctx, corrected)
	})
}

func (s *OpenAIGatewayService) recordManagedBPSError(ctx context.Context, account *Account, status int, headers http.Header, raw []byte, model string) {
	// Transient BPS service errors leave managed connection state intact.
	if status < http.StatusBadRequest || status >= http.StatusInternalServerError ||
		isOpenAIUpstreamSessionBlocked(raw) || isOpenAIRequestScoped403(account, status, raw) {
		return
	}
	// Keep only allowlisted access-state evidence before the shared policy
	// writes a durable account reason. BPS errors can echo request fields.
	if gjson.ValidBytes(raw) {
		for _, path := range []string{"error.code", "response.error.code", "detail.code", "code"} {
			if code := strings.ToLower(strings.TrimSpace(gjson.GetBytes(raw, path).String())); isOpenAIUpstreamAccessStateCode(code) {
				raw = []byte(`{"error":{"code":"` + code + `"}}`)
				break
			}
		}
	}
	s.handleOpenAIAccountUpstreamError(ctx, account, status, headers, raw, model)
}

const (
	ExcelBPSRateLimitedReason       = GatewayFailureReason("basispoints_rate_limited")
	ExcelBPSImageRequestBusyReason  = GatewayFailureReason("basispoints_image_request_busy")
	ExcelBPSImageBodyTooLargeReason = GatewayFailureReason("basispoints_image_body_too_large")
)

func newExcelBPSRateLimitedFailoverError(retryAfter string) *UpstreamFailoverError {
	failover := &UpstreamFailoverError{
		StatusCode: http.StatusTooManyRequests, Stage: GatewayFailureStageInference, Scope: GatewayFailureScopeAccount,
		Reason: ExcelBPSRateLimitedReason, NextAccountAction: NextAccountRetry,
		ClientStatusCode: http.StatusTooManyRequests, ClientMessage: "Excel BPS rate limit exceeded, please retry later",
	}
	if value := strings.TrimSpace(retryAfter); value != "" && len(value) <= 128 {
		_, secondsErr := strconv.ParseUint(value, 10, 32)
		_, dateErr := http.ParseTime(value)
		if secondsErr == nil || dateErr == nil {
			failover.ResponseHeaders = http.Header{"Retry-After": {value}}
		}
	}
	return failover
}

var managedBPSAdmission struct {
	sync.Mutex
	bytes    int64
	requests int
}

func (s *OpenAIGatewayService) admitManagedBPSRequest(bodyBytes int) (func(), error) {
	const maxBody = int64(64 << 20)
	const capacity = int64(1024 << 20)
	const maxRequests = 128
	limit := maxBody
	if s.cfg != nil && s.cfg.Gateway.MaxBodySize > 0 {
		limit = min(limit, s.cfg.Gateway.MaxBodySize)
	}
	if int64(bodyBytes) > limit {
		return nil, &UpstreamFailoverError{
			StatusCode: http.StatusRequestEntityTooLarge, Stage: GatewayFailureStageInference, Scope: GatewayFailureScopeRequest,
			Reason: ExcelBPSImageBodyTooLargeReason, NextAccountAction: NextAccountRetry,
			ClientStatusCode: http.StatusRequestEntityTooLarge, ClientMessage: "Request body exceeds the image relay ingress limit",
		}
	}
	weight := 8 * max(int64(bodyBytes), 1<<20)
	managedBPSAdmission.Lock()
	defer managedBPSAdmission.Unlock()
	if managedBPSAdmission.requests >= maxRequests || weight > capacity-managedBPSAdmission.bytes {
		return nil, &UpstreamFailoverError{
			StatusCode: http.StatusServiceUnavailable, Stage: GatewayFailureStageInference, Scope: GatewayFailureScopeRequest,
			Reason: ExcelBPSImageRequestBusyReason, NextAccountAction: NextAccountRetry,
			ClientStatusCode: http.StatusServiceUnavailable, ClientMessage: "Image relay request capacity is busy; retry later",
			ResponseHeaders: http.Header{"Retry-After": {"1"}},
		}
	}
	managedBPSAdmission.bytes += weight
	managedBPSAdmission.requests++
	return func() {
		managedBPSAdmission.Lock()
		defer managedBPSAdmission.Unlock()
		managedBPSAdmission.bytes -= weight
		managedBPSAdmission.requests--
	}, nil
}
