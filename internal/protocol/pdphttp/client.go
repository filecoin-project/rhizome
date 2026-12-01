package pdphttp

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// Client calls the PDP wire API at one configured service URL. It never
// follows redirects or forwards credentials to a returned Location.
type Client struct {
	base string
	http *http.Client
}

func NewClient(baseURL string, timeout time.Duration) (*Client, error) {
	u, err := parseBaseURL(baseURL)
	if err != nil {
		return nil, err
	}
	client, err := newHTTPClient(timeout)
	if err != nil {
		return nil, err
	}
	return &Client{base: strings.TrimSuffix(u.String(), "/"), http: client}, nil
}

func (c *Client) CreateAndAdd(ctx context.Context, request CreateRequest) (string, error) {
	return c.submit(ctx, createPath, request)
}

func (c *Client) AddPieces(ctx context.Context, dataSetID uint64, request AddRequest) (string, error) {
	return c.submit(ctx, piecesPath(dataSetID), request)
}

func (c *Client) submit(ctx context.Context, path string, request any) (string, error) {
	resp, err := c.request(ctx, http.MethodPost, path, request)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		return "", responseError(resp)
	}
	location := resp.Header.Values("Location")
	if len(location) == 1 {
		u, err := url.Parse(location[0])
		if err == nil && u.RawQuery == "" && !u.ForceQuery && !strings.Contains(location[0], "#") {
			escaped := u.EscapedPath()
			if slash := strings.LastIndexByte(escaped, '/'); slash >= 0 {
				if hash, ok := normalizeHash(escaped[slash+1:], false); ok {
					return hash, nil
				}
			}
		}
	}
	return "", errors.New("PDP response Location did not end in a transaction hash")
}

func (c *Client) CreateStatus(ctx context.Context, txHash string) (CreateStatus, error) {
	hash, ok := normalizeHash(txHash, true)
	if !ok {
		return CreateStatus{}, errors.New("invalid transaction hash")
	}
	var result CreateStatus
	if err := getStatus(ctx, c, createdPath+hash, &result); err != nil {
		return CreateStatus{}, err
	}
	if got, ok := normalizeHash(result.CreateMessageHash, false); !ok || got != hash {
		return CreateStatus{}, errors.New("PDP create status does not match requested transaction")
	}
	return result, nil
}

func (c *Client) AddStatus(ctx context.Context, dataSetID uint64, txHash string) (AddStatus, error) {
	hash, ok := normalizeHash(txHash, true)
	if !ok {
		return AddStatus{}, errors.New("invalid transaction hash")
	}
	// A dataset ID of zero is valid and must be present, not inferred from
	// an omitted field in an unrelated or incomplete response.
	var result struct {
		AddStatus
		DataSetID *uint64 `json:"dataSetId"`
	}
	if err := getStatus(ctx, c, addedPath(dataSetID, hash), &result); err != nil {
		return AddStatus{}, err
	}
	if got, ok := normalizeHash(result.TxHash, false); !ok || got != hash || result.DataSetID == nil || *result.DataSetID != dataSetID {
		return AddStatus{}, errors.New("PDP add status does not match requested dataset and transaction")
	}
	result.AddStatus.DataSetID = dataSetID
	return result.AddStatus, nil
}

func getStatus[T any](ctx context.Context, c *Client, path string, result *T) error {
	resp, err := c.request(ctx, http.MethodGet, path, nil)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return responseError(resp)
	}
	return readResponse(resp, result)
}

func (c *Client) Preflight(ctx context.Context, request PreflightRequest) (PreflightResponse, error) {
	resp, err := c.request(ctx, http.MethodPost, preflightPath, request)
	if err != nil {
		return PreflightResponse{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return PreflightResponse{}, responseError(resp)
	}
	var result PreflightResponse
	if err := readResponse(resp, &result); err != nil {
		return PreflightResponse{}, err
	}
	if result.UploadID == "" || result.MaxSize == 0 || !result.CreationExpiresAt.After(time.Now()) {
		return PreflightResponse{}, errors.New("preflight response did not return valid upload constraints")
	}
	switch result.UploadProtocol {
	case "":
		if u, err := parseBaseURL(result.CreationURL); err != nil || u.Scheme != "https" || result.UploadGrant == "" {
			return PreflightResponse{}, errors.New("preflight response did not return valid tus creation authorization")
		}
	case CurioPDPStreaming:
		if !ValidLoopbackURL(result.ServiceURL) || result.UploadGrant != "" ||
			result.CreationURL != strings.TrimRight(result.ServiceURL, "/")+"/pdp/piece/uploads" {
			return PreflightResponse{}, errors.New("preflight response did not return a loopback Curio upload route")
		}
	default:
		return PreflightResponse{}, errors.New("unknown preflight upload protocol")
	}
	return result, nil
}

func (c *Client) request(ctx context.Context, method, path string, payload any) (*http.Response, error) {
	var body io.Reader
	if payload != nil {
		b, err := encodeJSON(payload)
		if err != nil {
			return nil, err
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.base+path, body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	return c.http.Do(req)
}

func readResponse[T any](resp *http.Response, result *T) error {
	if resp.ContentLength > maxJSONBytes {
		return errors.New("PDP response body exceeds limit")
	}
	limited := &io.LimitedReader{R: resp.Body, N: maxJSONBytes + 1}
	err := decodeJSON(limited, result, false)
	if limited.N == 0 {
		return errors.New("PDP response body exceeds limit")
	}
	if err != nil {
		return fmt.Errorf("invalid PDP JSON response: %w", err)
	}
	return nil
}

func responseError(resp *http.Response) error {
	const maxErrorBytes = 4 << 10
	b, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorBytes))
	return &HTTPError{StatusCode: resp.StatusCode, Message: strings.TrimSpace(string(b))}
}

func newHTTPClient(timeout time.Duration) (*http.Client, error) {
	if timeout <= 0 {
		return nil, errors.New("HTTP timeout must be positive")
	}
	return &http.Client{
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
	}, nil
}
