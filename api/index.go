package handler

import (
	"context"
	"net/http"
	"sync"

	"kumopod-backend/internal/httpx"
	"kumopod-backend/internal/server"
)

var (
	initOnce sync.Once
	app      *server.App
	initErr  error
)

// Handler is the Vercel Go Serverless Function entrypoint.
func Handler(w http.ResponseWriter, r *http.Request) {
	initOnce.Do(func() {
		app, initErr = server.New(context.Background())
	})

	if initErr != nil {
		httpx.WriteJSON(w, http.StatusInternalServerError, map[string]any{
			"error":   "backend_init_failed",
			"message": initErr.Error(),
		})
		return
	}

	app.Router.ServeHTTP(w, r)
}
