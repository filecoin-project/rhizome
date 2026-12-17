package pdphttp

import (
	"context"
	"errors"
	"net/http"
	"strconv"
)

// Backend owns admission and status. A successful write must return the first
// durable transaction hash, not a tracking ID or replacement.
type Backend interface {
	CreateAndAdd(ctx context.Context, request CreateRequest) (txHash string, err error)
	AddPieces(ctx context.Context, dataSetID uint64, request AddRequest) (txHash string, err error)
	CreateStatus(ctx context.Context, txHash string) (CreateStatus, error)
	AddStatus(ctx context.Context, dataSetID uint64, txHash string) (AddStatus, error)
	Preflight(ctx context.Context, request PreflightRequest) (PreflightResponse, error)
}

// NewHandler matches paths relative to a deployment and emits status Locations
// under its canonical path. The caller resolves the selector before delegation.
func NewHandler(locationPrefix string, backend Backend) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST "+createPath, func(w http.ResponseWriter, r *http.Request) {
		var req CreateRequest
		if !readRequest(w, r, &req) {
			return
		}
		hash, err := backend.CreateAndAdd(r.Context(), req)
		writeAccepted(w, hash, err, locationPrefix+createdPath)
	})
	mux.HandleFunc("POST "+dataSetsPath+"/{dataSetID}/pieces", func(w http.ResponseWriter, r *http.Request) {
		id, ok := readDataSetID(w, r)
		if !ok {
			return
		}
		var req AddRequest
		if !readRequest(w, r, &req) {
			return
		}
		hash, err := backend.AddPieces(r.Context(), id, req)
		writeAccepted(w, hash, err, locationPrefix+piecesPath(id)+"/added/")
	})
	mux.HandleFunc("GET "+createdPath+"{txHash}", func(w http.ResponseWriter, r *http.Request) {
		hash, ok := readHash(w, r)
		if !ok {
			return
		}
		status, err := backend.CreateStatus(r.Context(), hash)
		if err != nil {
			writeBackendError(w, err)
			return
		}
		status.CreateMessageHash = hash
		writeJSON(w, status)
	})
	mux.HandleFunc("GET "+dataSetsPath+"/{dataSetID}/pieces/added/{txHash}", func(w http.ResponseWriter, r *http.Request) {
		id, ok := readDataSetID(w, r)
		if !ok {
			return
		}
		hash, ok := readHash(w, r)
		if !ok {
			return
		}
		status, err := backend.AddStatus(r.Context(), id, hash)
		if err != nil {
			writeBackendError(w, err)
			return
		}
		status.TxHash = hash
		status.DataSetID = id
		writeJSON(w, status)
	})
	mux.HandleFunc("POST "+preflightPath, func(w http.ResponseWriter, r *http.Request) {
		var req PreflightRequest
		if !readRequest(w, r, &req) {
			return
		}
		result, err := backend.Preflight(r.Context(), req)
		if err != nil {
			writeBackendError(w, err)
			return
		}
		writeJSON(w, result)
	})
	for _, path := range []string{createPath, dataSetsPath + "/{dataSetID}/pieces", preflightPath} {
		mux.HandleFunc("OPTIONS "+path, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Access-Control-Allow-Methods", "POST")
			w.Header().Set("Access-Control-Allow-Headers", "Content-Type")
			w.WriteHeader(http.StatusNoContent)
		})
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		// These requests do not use ambient authentication; commit authority
		// comes from the signed FWSS payload, not the browser origin.
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Access-Control-Expose-Headers", "Location, Retry-After, Rhizome-Error")
		mux.ServeHTTP(w, r)
	})
}

func readRequest[T any](w http.ResponseWriter, r *http.Request, dst *T) bool {
	if r.ContentLength > maxJSONBytes {
		http.Error(w, "JSON body exceeds limit", http.StatusRequestEntityTooLarge)
		return false
	}
	err := decodeJSON(http.MaxBytesReader(w, r.Body, maxJSONBytes), dst)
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
		for name, values := range public.Header {
			w.Header()[name] = values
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
