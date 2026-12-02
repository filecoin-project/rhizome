package main

import (
	"context"
	"encoding/json"
	"net/http"
	"time"

	"github.com/filecoin-project/rhizome/internal/protocol/piececid"
	"github.com/filecoin-project/rhizome/internal/storage"
)

func runClaims(claims, drain context.Context, run func(context.Context) error, onError func(error)) {
	// SQL-only work does not need a separate drain context. Its transaction
	// either committed or the durable wake is still due.
	for claims.Err() == nil && drain.Err() == nil {
		if err := run(claims); err != nil && claims.Err() == nil {
			onError(err)
		}
		select {
		case <-claims.Done():
			return
		case <-time.After(time.Second):
		}
	}
}

func protectionStatus(worker *storage.Worker) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		piece, err := piececid.ParseText(r.PathValue("pieceCID"))
		if err != nil {
			http.Error(w, "invalid PieceCID", http.StatusBadRequest)
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
		defer cancel()
		progress, err := worker.Progress(ctx, piece.String())
		if err != nil {
			http.Error(w, "protection evidence unavailable", http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		_ = json.NewEncoder(w).Encode(progress)
	}
}
