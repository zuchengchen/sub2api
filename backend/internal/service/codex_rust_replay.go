package service

import (
	"bytes"
	"io"
	"net/http"

	"github.com/Wei-Shaw/sub2api/internal/pkg/codextransport"
)

// A downstream write guard cannot prove whether a request already ran. Use
// the actual response/connection rather than re-evaluating the rollout after
// a switch, or treating a safe fallback to Go as a Rust attempt.
func rustCodexWS(conn any) bool {
	_, ok := conn.(*codextransport.WS)
	return ok
}

func (lease *openAIWSConnLease) businessTransportError(err error) error {
	if lease != nil && lease.conn != nil && rustCodexWS(lease.conn.ws) {
		return codextransport.NoReplay(err)
	}
	return err
}

// A partial HTTP rejection cannot authorize a repair or a new attempt.
// Keep the original error path for non-Rust requests and complete rejections.
func rustCodexIncompleteRejection(resp *http.Response, complete bool) error {
	if !complete && codextransport.IsResponse(resp) {
		return codextransport.NoReplay(ErrOpenAIUpstreamStreamTruncated)
	}
	return nil
}

// Rewinding a partial rejection must not turn a failed read into a clean
// EOF. Keep the bytes for diagnostics and any authoritative metering.
type rustCodexRejectionReader struct {
	io.Closer
	body  *bytes.Reader
	cause error
}

func (r *rustCodexRejectionReader) Read(p []byte) (int, error) {
	n, err := r.body.Read(p)
	if err == io.EOF {
		return n, r.cause
	}
	return n, err
}
