package pdphttp

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"
)

var (
	// ErrPieceUnavailable means the HEAD did not establish current access to
	// the full piece and its raw length at the configured direct endpoint.
	ErrPieceUnavailable = errors.New("piece source unconfirmed")
	// ErrPieceSizeMismatch means the otherwise valid HEAD advertised a raw
	// length different from the signed piece's expected raw length.
	ErrPieceSizeMismatch = errors.New("piece source length mismatch")
)

// PieceSource checks one trusted provider's configured direct public retrieval
// route. HEAD is only evidence of current access and advertised length.
type PieceSource struct {
	prefix string
	http   *http.Client
}

// NewPieceSource takes the entire configured route prefix before the CID, e.g.
// https://provider.example/deployment/public/. Current Curio redirects /piece/;
// configure the direct /public/ route, not its legacy redirect.
func NewPieceSource(routePrefix string, timeout time.Duration) (*PieceSource, error) {
	u, err := parseBaseURL(routePrefix)
	if err != nil {
		return nil, err
	}
	if timeout <= 0 {
		return nil, errors.New("HTTP timeout must be positive")
	}
	client := &http.Client{
		Transport: &http.Transport{
			DialContext:            (&net.Dialer{Timeout: timeout, KeepAlive: 30 * time.Second}).DialContext,
			ForceAttemptHTTP2:      true,
			DisableCompression:     true,
			IdleConnTimeout:        90 * time.Second,
			MaxIdleConns:           16,
			MaxResponseHeaderBytes: maxResponseHeaderBytes,
		},
		Timeout: timeout,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	prefix := u.String()
	if !strings.HasSuffix(prefix, "/") {
		prefix += "/"
	}
	return &PieceSource{prefix: prefix, http: client}, nil
}

// Head confirms access to a piece and returns the exact configured retrieval URL.
func (p *PieceSource) Head(ctx context.Context, pieceCID string, expectedRawSize uint64) (string, error) {
	// CID semantics are owned by the caller; here it must be a single safe
	// path segment (the canonical PieceCIDv2 string is multibase base32).
	if pieceCID == "" {
		return "", fmt.Errorf("%w: missing PieceCID", ErrPieceUnavailable)
	}
	for i := range len(pieceCID) {
		c := pieceCID[i]
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9') {
			return "", fmt.Errorf("%w: invalid PieceCID path segment", ErrPieceUnavailable)
		}
	}
	retrievalURL := p.prefix + pieceCID
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, retrievalURL, nil)
	if err != nil {
		return "", fmt.Errorf("%w: %w", ErrPieceUnavailable, err)
	}
	req.Header.Set("Accept-Encoding", "identity")
	req.Header.Set("Cache-Control", "no-cache, no-store")
	resp, err := p.http.Do(req)
	if err != nil {
		return "", fmt.Errorf("%w: %w", ErrPieceUnavailable, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("%w: HTTP %d", ErrPieceUnavailable, resp.StatusCode)
	}
	if encoding := resp.Header.Values("Content-Encoding"); len(encoding) != 0 &&
		(len(encoding) != 1 || !strings.EqualFold(encoding[0], "identity")) {
		return "", fmt.Errorf("%w: incompatible Content-Encoding", ErrPieceUnavailable)
	}
	if len(resp.Header.Values("Content-Range")) != 0 {
		return "", fmt.Errorf("%w: unexpected Content-Range", ErrPieceUnavailable)
	}
	for _, age := range resp.Header.Values("Age") {
		if age != "0" {
			return "", fmt.Errorf("%w: cached HEAD response", ErrPieceUnavailable)
		}
	}
	length := resp.Header.Values("Content-Length")
	if len(length) != 1 {
		return "", fmt.Errorf("%w: missing or ambiguous Content-Length", ErrPieceUnavailable)
	}
	size, err := strconv.ParseUint(length[0], 10, 64)
	if err != nil {
		return "", fmt.Errorf("%w: invalid Content-Length", ErrPieceUnavailable)
	}
	if size != expectedRawSize {
		return "", fmt.Errorf("%w: got %d bytes, expected %d", ErrPieceSizeMismatch, size, expectedRawSize)
	}
	return retrievalURL, nil
}
