package api

import (
	"net/http"

	"github.com/Zedtel-Software/diffuse/internal/quotes"
)

// searchQuotes finds where something was said. "enabled" is false without a Jellyfin server.
func (s *Server) searchQuotes(w http.ResponseWriter, r *http.Request) {
	if s.Quotes == nil {
		writeJSON(w, http.StatusOK, map[string]any{"enabled": false, "hits": []quotes.Hit{}})
		return
	}
	status := s.Quotes.Status()
	writeJSON(w, http.StatusOK, map[string]any{
		"enabled": true, "items": status.Items, "indexing": status.Indexing,
		"hits": s.Quotes.Search(r.URL.Query().Get("q"), 30),
	})
}
