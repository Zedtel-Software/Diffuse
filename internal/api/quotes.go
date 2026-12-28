package api

import (
	"net/http"

	"github.com/Zedtel-Software/diffuse/internal/quotes"
)

// searchQuotes finds where something was said. "enabled" is false without a Jellyfin server.
func (s *Server) searchQuotes(w http.ResponseWriter, r *http.Request) {
	index := s.Quotes.Load()
	if index == nil {
		writeJSON(w, http.StatusOK, map[string]any{"enabled": false, "hits": []quotes.Hit{}})
		return
	}
	status := index.Status()
	writeJSON(w, http.StatusOK, map[string]any{
		"enabled": true, "items": status.Items, "indexing": status.Indexing,
		"hits": s.quotesFor(r, index.Search(r.URL.Query().Get("q"), 30)),
	})
}

// quotesFor keeps the films and shows a person may see in Jellyfin. The index holds them all.
func (s *Server) quotesFor(r *http.Request, hits []quotes.Hit) []quotes.Hit {
	me := person(r)
	if me.Admin {
		return hits
	}
	out := []quotes.Hit{}
	if s.Providers == nil {
		return out
	}
	var ids []string
	for _, h := range hits {
		ids = append(ids, h.ItemID)
	}
	visible := s.Providers.Visible(r.Context(), me.Jellyfin, me.Account.JellyfinID, ids)
	for _, h := range hits {
		if visible[h.ItemID] {
			out = append(out, h)
		}
	}
	return out
}
