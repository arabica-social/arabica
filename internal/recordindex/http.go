package recordindex

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
)

func (s *Store) Handler(password string) http.Handler {
	expected := sha256.Sum256([]byte(password))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		user, pass, ok := r.BasicAuth()
		actual := sha256.Sum256([]byte(pass))
		userHash := sha256.Sum256([]byte(user))
		expectedUser := sha256.Sum256([]byte("arabica"))
		valid := subtle.ConstantTimeCompare(actual[:], expected[:]) & subtle.ConstantTimeCompare(userHash[:], expectedUser[:])
		if !ok || password == "" || valid != 1 {
			w.Header().Set("WWW-Authenticate", `Basic realm="arabica-index"`)
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		if r.Method != http.MethodGet {
			w.Header().Set("Allow", "GET")
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		limit := MaxPageSize
		if raw := r.URL.Query().Get("limit"); raw != "" {
			var err error
			limit, err = strconv.Atoi(raw)
			if err != nil || limit < 1 || limit > MaxPageSize {
				http.Error(w, "invalid limit", http.StatusBadRequest)
				return
			}
		}
		var result any
		var err error
		switch r.URL.Path {
		case "/health":
			result = map[string]string{"status": "ok"}
		case "/v1/stats":
			var stats Stats
			stats, err = s.Stats(r.Context())
			result = stats
		case "/v1/snapshot":
			result, err = s.Snapshot(r.Context(), r.URL.Query().Get("next"), limit)
		case "/v1/changes":
			result, err = s.Changes(r.Context(), r.URL.Query().Get("cursor"), limit)
		default:
			http.NotFound(w, r)
			return
		}
		if err != nil {
			status := http.StatusInternalServerError
			message := "record index unavailable"
			if errors.Is(err, ErrCursorExpired) {
				status = http.StatusGone
				message = "cursor expired"
			} else if errors.Is(err, ErrInvalidCursor) {
				status = http.StatusBadRequest
				message = "invalid cursor"
			}
			http.Error(w, message, status)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(result)
	})
}
