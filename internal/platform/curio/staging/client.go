package staging

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/filecoin-project/rhizome/internal/protocol/piececid"
)

// Config names the concrete integration endpoints for one provider service.
// A missing endpoint disables that operation; no legacy PDP route is inferred.
type Config struct {
	Audience      string
	RefreshURL    string
	PullURL       string
	PullStatusURL string
	Timeout       time.Duration
	GrantTTL      time.Duration
}

type Client struct {
	cfg    Config
	signer *Signer
	http   *http.Client
}

func NewClient(cfg Config, signer *Signer) (*Client, error) {
	if cfg.Audience == "" || cfg.Timeout <= 0 || cfg.GrantTTL <= time.Second || signer == nil {
		return nil, errors.New("provider audience, timeout, grant lifetime and signer are required")
	}
	for _, endpoint := range []string{cfg.RefreshURL, cfg.PullURL, cfg.PullStatusURL} {
		if endpoint != "" && !ValidHTTPSURL(endpoint) {
			return nil, errors.New("provider endpoints must be absolute HTTPS URLs without credentials, queries or fragments")
		}
	}
	return &Client{cfg: cfg, signer: signer, http: &http.Client{
		Transport: &http.Transport{
			DialContext:            (&net.Dialer{Timeout: cfg.Timeout, KeepAlive: 30 * time.Second}).DialContext,
			ForceAttemptHTTP2:      true,
			DisableCompression:     true,
			IdleConnTimeout:        90 * time.Second,
			MaxIdleConns:           16,
			MaxResponseHeaderBytes: 32 << 10,
		},
		Timeout: cfg.Timeout,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}}, nil
}

func ValidHTTPSURL(raw string) bool {
	u, err := url.Parse(raw)
	return err == nil && u.Scheme == "https" && u.Hostname() != "" && u.User == nil &&
		u.RawQuery == "" && !u.ForceQuery && !strings.Contains(raw, "#")
}

// RefreshRequest addresses an uploaded copy by PieceCID, or an exact pulled
// copy when StagingRef is also present. The requested deadline is absolute.
type RefreshRequest struct {
	PieceCID    string    `json:"pieceCid"`
	StagingRef  string    `json:"stagingRef,omitempty"`
	RetainUntil time.Time `json:"retainUntil"`
}

type RefreshResult struct {
	PieceCID      string    `json:"pieceCid"`
	StagingRef    string    `json:"stagingRef,omitempty"`
	RetainedUntil time.Time `json:"retainedUntil"`
	WitnessReady  bool      `json:"witnessReady"`
}

func (c *Client) Refresh(ctx context.Context, request RefreshRequest) (RefreshResult, error) {
	if c.cfg.RefreshURL == "" {
		return RefreshResult{}, ErrNotConfigured
	}
	if !canonicalPiece(request.PieceCID) || request.RetainUntil.IsZero() {
		return RefreshResult{}, errors.New("refresh requires a canonical PieceCID and an absolute deadline")
	}
	request.RetainUntil = request.RetainUntil.UTC()
	var result RefreshResult
	if err := c.call(ctx, http.MethodPost, c.cfg.RefreshURL, "parking.refresh", "", request, &result); err != nil {
		return RefreshResult{}, err
	}
	if result.PieceCID != request.PieceCID || (request.StagingRef != "" && result.StagingRef != request.StagingRef) ||
		!result.RetainedUntil.After(time.Now()) {
		return RefreshResult{}, errors.New("provider did not return a correlated future retention guarantee")
	}
	return result, nil
}

type PullRequest struct {
	TransferID string `json:"transferId"`
	PieceCID   string `json:"pieceCid"`
	SourceURL  string `json:"sourceUrl"`
	MaxSize    uint64 `json:"maxSize,omitempty"`
}

type PullState string

const (
	PullPending PullState = "pending"
	PullParked  PullState = "parked"
	PullFailed  PullState = "failed"
	PullExpired PullState = "expired"
)

type PullResult struct {
	TransferID    string    `json:"transferId"`
	PieceCID      string    `json:"pieceCid"`
	StagingRef    string    `json:"stagingRef,omitempty"`
	State         PullState `json:"state"`
	RetainedUntil time.Time `json:"retainedUntil"`
}

func (c *Client) Pull(ctx context.Context, request PullRequest) (PullResult, error) {
	return c.pull(ctx, http.MethodPost, c.cfg.PullURL, "pull.create", request)
}

// PullStatus renews only credentials. The caller must pass the same persisted
// transfer identity and request parameters as on the original issue.
func (c *Client) PullStatus(ctx context.Context, request PullRequest) (PullResult, error) {
	if c.cfg.PullStatusURL == "" {
		return PullResult{}, ErrNotConfigured
	}
	query := url.Values{"transferId": {request.TransferID}}
	return c.pull(ctx, http.MethodGet, c.cfg.PullStatusURL+"?"+query.Encode(), "pull.status", request)
}

func (c *Client) pull(ctx context.Context, method, endpoint, operation string, request PullRequest) (PullResult, error) {
	if endpoint == "" {
		return PullResult{}, ErrNotConfigured
	}
	piece, err := piececid.ParseText(request.PieceCID)
	if request.TransferID == "" || err != nil || piece.String() != request.PieceCID || !ValidHTTPSURL(request.SourceURL) ||
		(request.MaxSize != 0 && uint64(piece.RawSize()) > request.MaxSize) {
		return PullResult{}, errors.New("pull requires a transfer ID, canonical PieceCID and HTTPS source within the size limit")
	}
	var result PullResult
	if err := c.call(ctx, method, endpoint, operation, request.TransferID, request, &result); err != nil {
		return PullResult{}, err
	}
	if result.TransferID != request.TransferID || result.PieceCID != request.PieceCID {
		return PullResult{}, errors.New("provider returned an uncorrelated pull result")
	}
	switch result.State {
	case PullPending, PullFailed, PullExpired:
	case PullParked:
		// An old successful pull remains an observation of success. Callers
		// separately evaluate whether its returned staging guarantee is live.
		if result.StagingRef == "" || result.RetainedUntil.IsZero() {
			return PullResult{}, errors.New("parked pull has no staging reference or retention guarantee")
		}
	default:
		return PullResult{}, errors.New("provider returned an unknown pull state")
	}
	return result, nil
}

func canonicalPiece(cid string) bool {
	piece, err := piececid.ParseText(cid)
	return err == nil && piece.String() == cid
}

// HTTPError preserves the status without embedding potentially sensitive or
// untrusted response bodies. A missing or ambiguous response is not success.
type HTTPError struct{ StatusCode int }

func (e *HTTPError) Error() string { return fmt.Sprintf("provider returned HTTP %d", e.StatusCode) }

func (c *Client) call(ctx context.Context, method, endpoint, operation, transferID string, request, result any) error {
	payload, err := json.Marshal(request)
	if err != nil {
		return err
	}
	digest := sha256.Sum256(payload)
	grant, err := c.signer.sign(c.cfg.Audience, time.Now().Add(c.cfg.GrantTTL), grantClaims{
		Operation: operation, TransferID: transferID, RequestDigest: hex.EncodeToString(digest[:]),
	})
	if err != nil {
		return err
	}
	var body io.Reader
	if method == http.MethodPost {
		body = bytes.NewReader(payload)
	}
	req, err := http.NewRequestWithContext(ctx, method, endpoint, body)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+grant)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Cache-Control", "no-store")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	ok := resp.StatusCode == http.StatusOK ||
		(operation == "pull.create" && (resp.StatusCode == http.StatusCreated || resp.StatusCode == http.StatusAccepted))
	if !ok {
		return &HTTPError{StatusCode: resp.StatusCode}
	}
	const maxJSON = 32 << 10
	b, err := io.ReadAll(io.LimitReader(resp.Body, maxJSON+1))
	if err != nil {
		return err
	}
	if len(b) > maxJSON {
		return errors.New("provider response exceeds the JSON size limit")
	}
	return json.Unmarshal(b, result)
}
