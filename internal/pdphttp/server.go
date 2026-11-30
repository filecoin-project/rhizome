package pdphttp

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"
)

// Backend owns authentication, admission, and status. A successful write must
// return the first durable transaction hash, not a tracking ID or replacement.
// token is the Bearer credential without the scheme, or empty when not supplied.
type Backend interface {
	CreateAndAdd(ctx context.Context, token string, request CreateRequest) (txHash string, err error)
	AddPieces(ctx context.Context, token string, dataSetID uint64, request AddRequest) (txHash string, err error)
	CreateStatus(ctx context.Context, token string, txHash string) (CreateStatus, error)
	AddStatus(ctx context.Context, token string, dataSetID uint64, txHash string) (AddStatus, error)
	Preflight(ctx context.Context, token string, idempotencyKey string, request PreflightRequest) (PreflightResponse, error)
}

// NewHandler serves the PDP submission/status paths and legacy preflight at
// their standard paths. Configure request header limits and deadlines on the
// surrounding http.Server.
func NewHandler(backend Backend) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST "+createPath, withBearer(func(w http.ResponseWriter, r *http.Request, token string) {
		var req CreateRequest
		if !readRequest(w, r, &req) {
			return
		}
		hash, err := backend.CreateAndAdd(r.Context(), token, req)
		writeAccepted(w, hash, err, createdPath)
	}))
	mux.HandleFunc("POST "+dataSetsPath+"/{dataSetID}/pieces", withBearer(func(w http.ResponseWriter, r *http.Request, token string) {
		id, ok := readDataSetID(w, r)
		if !ok {
			return
		}
		var req AddRequest
		if !readRequest(w, r, &req) {
			return
		}
		hash, err := backend.AddPieces(r.Context(), token, id, req)
		writeAccepted(w, hash, err, piecesPath(id)+"/added/")
	}))
	mux.HandleFunc("GET "+createdPath+"{txHash}", withBearer(func(w http.ResponseWriter, r *http.Request, token string) {
		hash, ok := readHash(w, r)
		if !ok {
			return
		}
		status, err := backend.CreateStatus(r.Context(), token, hash)
		if err != nil {
			writeBackendError(w, err)
			return
		}
		status.CreateMessageHash = hash
		writeJSON(w, status)
	}))
	mux.HandleFunc("GET "+dataSetsPath+"/{dataSetID}/pieces/added/{txHash}", withBearer(func(w http.ResponseWriter, r *http.Request, token string) {
		id, ok := readDataSetID(w, r)
		if !ok {
			return
		}
		hash, ok := readHash(w, r)
		if !ok {
			return
		}
		status, err := backend.AddStatus(r.Context(), token, id, hash)
		if err != nil {
			writeBackendError(w, err)
			return
		}
		status.TxHash = hash
		status.DataSetID = id
		writeJSON(w, status)
	}))
	mux.HandleFunc("POST "+preflightPath, withBearer(func(w http.ResponseWriter, r *http.Request, token string) {
		keys := r.Header.Values("Idempotency-Key")
		var key string
		if len(keys) > 1 {
			http.Error(w, "multiple Idempotency-Key headers", http.StatusBadRequest)
			return
		}
		if len(keys) == 1 {
			key = keys[0]
		}
		var req PreflightRequest
		if !readRequest(w, r, &req) {
			return
		}
		result, err := backend.Preflight(r.Context(), token, key, req)
		if err != nil {
			writeBackendError(w, err)
			return
		}
		writeJSON(w, result)
	}))
	return mux
}

func withBearer(handle func(http.ResponseWriter, *http.Request, string)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		var token string
		if auth := r.Header.Values("Authorization"); len(auth) > 0 {
			scheme, credential, ok := strings.Cut(auth[0], " ")
			token = strings.TrimLeft(credential, " ")
			if len(auth) != 1 || !ok || !strings.EqualFold(scheme, "Bearer") || token == "" || strings.ContainsAny(token, " \t,") {
				w.Header().Set("WWW-Authenticate", "Bearer")
				http.Error(w, "invalid Bearer authorization", http.StatusUnauthorized)
				return
			}
		}
		handle(w, r, token)
	}
}

func readRequest[T any](w http.ResponseWriter, r *http.Request, dst *T) bool {
	if r.ContentLength > maxJSONBytes {
		http.Error(w, "JSON body exceeds limit", http.StatusRequestEntityTooLarge)
		return false
	}
	err := decodeJSON(http.MaxBytesReader(w, r.Body, maxJSONBytes), dst, true)
	if err == nil {
		return true
	}
	var maxErr *http.MaxBytesError
	if errors.As(err, &maxErr) {
		http.Error(w, "JSON body exceeds limit", http.StatusRequestEntityTooLarge)
	} else {
		http.Error(w, "invalid JSON body", http.StatusBadRequest)
	}
	return false
}

func readDataSetID(w http.ResponseWriter, r *http.Request) (uint64, bool) {
	id, err := strconv.ParseUint(r.PathValue("dataSetID"), 10, 64)
	if err != nil {
		http.Error(w, "invalid data set ID", http.StatusBadRequest)
		return 0, false
	}
	return id, true
}

func readHash(w http.ResponseWriter, r *http.Request) (string, bool) {
	hash, ok := normalizeHash(r.PathValue("txHash"), true)
	if !ok {
		http.Error(w, "invalid transaction hash", http.StatusBadRequest)
	}
	return hash, ok
}

func writeAccepted(w http.ResponseWriter, hash string, err error, statusPrefix string) {
	if err != nil {
		writeBackendError(w, err)
		return
	}
	canonical, ok := normalizeHash(hash, false)
	if !ok {
		http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Location", statusPrefix+canonical)
	w.WriteHeader(http.StatusCreated)
}

func writeBackendError(w http.ResponseWriter, err error) {
	var public *HTTPError
	if errors.As(err, &public) && public.StatusCode >= 400 && public.StatusCode <= 599 {
		if public.StatusCode == http.StatusUnauthorized {
			w.Header().Set("WWW-Authenticate", "Bearer")
		}
		message := public.Message
		if message == "" {
			message = http.StatusText(public.StatusCode)
		}
		http.Error(w, message, public.StatusCode)
		return
	}
	http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
}
