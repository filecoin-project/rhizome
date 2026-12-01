// Package pdphttp implements the Synapse PDP HTTP wire protocol. It does not
// authorize requests, interpret signed payloads, or decide storage policy.
package pdphttp

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

const (
	dataSetsPath  = "/pdp/data-sets"
	createPath    = dataSetsPath + "/create-and-add"
	createdPath   = dataSetsPath + "/created/"
	preflightPath = "/uploads/preflight"

	maxJSONBytes           = 1 << 20
	maxResponseHeaderBytes = 32 << 10
)

// SubPiece and Piece preserve Curio's piece envelope; order is significant.
type SubPiece struct {
	SubPieceCID string `json:"subPieceCid"`
}

type Piece struct {
	PieceCID  string     `json:"pieceCid"`
	SubPieces []SubPiece `json:"subPieces"`
}

type AddRequest struct {
	Pieces    []Piece  `json:"pieces"`
	ExtraData string   `json:"extraData"`
	UploadIDs []string `json:"uploadIds,omitempty"`
}

type CreateRequest struct {
	RecordKeeper string `json:"recordKeeper"`
	AddRequest
}

type CreateStatus struct {
	CreateMessageHash string   `json:"createMessageHash"`
	DataSetCreated    bool     `json:"dataSetCreated"`
	Service           string   `json:"service"`
	TxStatus          string   `json:"txStatus"`
	OK                *bool    `json:"ok"`
	DataSetID         *uint64  `json:"dataSetId,omitempty"`
	ConfirmedTxHash   string   `json:"confirmedTxHash,omitempty"`
	ConfirmedPieceIDs []uint64 `json:"confirmedPieceIds,omitempty"`
}

type AddStatus struct {
	TxHash            string   `json:"txHash"`
	TxStatus          string   `json:"txStatus"`
	DataSetID         uint64   `json:"dataSetId"`
	PieceCount        int      `json:"pieceCount"`
	AddMessageOK      *bool    `json:"addMessageOk"`
	PiecesAdded       bool     `json:"piecesAdded"`
	ConfirmedPieceIDs []uint64 `json:"confirmedPieceIds,omitempty"`
	ConfirmedTxHash   string   `json:"confirmedTxHash,omitempty"`
}

type PreflightRequest struct {
	Size     *uint64 `json:"size,omitempty"`
	PieceCID string  `json:"pieceCid,omitempty"`
}

const CurioPDPStreaming = "curio-pdp-streaming"

type PreflightResponse struct {
	UploadID          string    `json:"uploadId"`
	CreationURL       string    `json:"creationUrl"`
	UploadGrant       string    `json:"uploadGrant,omitempty"`
	UploadProtocol    string    `json:"uploadProtocol,omitempty"`
	ServiceURL        string    `json:"serviceURL,omitempty"`
	MaxSize           uint64    `json:"maxSize"`
	CreationExpiresAt time.Time `json:"creationExpiresAt"`
}

// HTTPError is either a remote HTTP error or an explicitly public error from a
// server Backend. A server only exposes Backend errors of this type (4xx/5xx).
type HTTPError struct {
	StatusCode int
	Message    string
}

func (e *HTTPError) Error() string {
	if e.Message != "" {
		return fmt.Sprintf("HTTP %d: %s", e.StatusCode, e.Message)
	}
	return fmt.Sprintf("HTTP %d", e.StatusCode)
}

func piecesPath(dataSetID uint64) string {
	return dataSetsPath + "/" + strconv.FormatUint(dataSetID, 10) + "/pieces"
}

func addedPath(dataSetID uint64, hash string) string {
	return piecesPath(dataSetID) + "/added/" + hash
}

func normalizeHash(s string, allowBare bool) (string, bool) {
	if len(s) == 66 && strings.EqualFold(s[:2], "0x") {
		s = s[2:]
	} else if !allowBare {
		return "", false
	}
	if len(s) != 64 {
		return "", false
	}
	for i := range len(s) {
		c := s[i]
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F') {
			return "", false
		}
	}
	return "0x" + strings.ToLower(s), true
}

func parseBaseURL(raw string) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Hostname() == "" || u.User != nil ||
		u.RawQuery != "" || u.ForceQuery || strings.Contains(raw, "#") {
		return nil, errors.New("expected an absolute HTTP(S) URL without credentials, query or fragment")
	}
	return u, nil
}

// ValidLoopbackURL permits the disposable Curio transport, never an HTTP
// hostname that could resolve outside the fixture.
func ValidLoopbackURL(raw string) bool {
	u, err := parseBaseURL(raw)
	return err == nil && u.Scheme == "http" && (u.Hostname() == "127.0.0.1" || u.Hostname() == "::1")
}

// decodeJSON requires one non-null JSON value, including when the type permits
// an object with all fields omitted. The caller bounds the underlying reader.
func decodeJSON[T any](r io.Reader, dst *T, strict bool) error {
	dec := json.NewDecoder(r)
	if strict {
		dec.DisallowUnknownFields()
	}
	var value *T
	if err := dec.Decode(&value); err != nil {
		return err
	}
	if value == nil {
		return errors.New("expected a JSON object")
	}
	var extra struct{}
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		if err != nil {
			return err
		}
		return errors.New("expected exactly one JSON value")
	}
	*dst = *value
	return nil
}

func encodeJSON(value any) ([]byte, error) {
	b, err := json.Marshal(value)
	if err != nil {
		return nil, err
	}
	if len(b) > maxJSONBytes {
		return nil, errors.New("JSON body exceeds limit")
	}
	return b, nil
}

func writeJSON(w http.ResponseWriter, value any) {
	b, err := encodeJSON(value)
	if err != nil {
		http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(b)
}
