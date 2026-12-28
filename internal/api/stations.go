package api

import (
	"net/http"
	"strings"
	"time"

	"github.com/Zedtel-Software/diffuse/internal/library"
	"github.com/Zedtel-Software/diffuse/internal/station"
	"github.com/Zedtel-Software/diffuse/internal/store"
)

type stationView struct {
	store.Station
	Status station.Status `json:"status"`
}

func (s *Server) listStations(w http.ResponseWriter, r *http.Request) {
	out := []stationView{}
	for _, x := range s.Store.Stations() {
		out = append(out, stationView{x, s.Stations.Status(x.ID)})
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) saveStation(w http.ResponseWriter, r *http.Request, id string, created time.Time, code int) {
	var x store.Station
	if err := decode(r, &x); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	x.ID, x.CreatedAt, x.UpdatedAt = id, created, time.Now().UTC()
	x.Name, x.Number = strings.TrimSpace(x.Name), strings.TrimSpace(x.Number)
	for _, other := range s.Store.Stations() {
		if other.ID != id && other.Number == x.Number {
			writeError(w, http.StatusConflict, "number "+x.Number+" is "+other.Name)
			return
		}
	}
	if err := station.Validate(x); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	for _, c := range x.Collections {
		if c.Start == "" || c.Order == "shuffle" {
			continue
		}
		// Before the library is read there's nothing to compare with.
		if items, _ := s.Library.Search(c.Query); len(items) > 0 {
			if _, ok := library.FindStart(items, c.Start); !ok {
				writeError(w, http.StatusBadRequest, c.Key+": it has no "+c.Start+" to start at")
				return
			}
		}
	}
	if err := s.Stations.Save(x, false); err != nil {
		s.fail(w, err)
		return
	}
	s.Log.Info("channel saved", "channel", x.Name, "number", x.Number)
	writeJSON(w, code, stationView{x, s.Stations.Status(x.ID)})
}

func (s *Server) createStation(w http.ResponseWriter, r *http.Request) {
	s.saveStation(w, r, store.NewID(), time.Now().UTC(), http.StatusCreated)
}

func (s *Server) updateStation(w http.ResponseWriter, r *http.Request) {
	old, err := s.Store.Station(r.PathValue("id"))
	if err != nil {
		s.fail(w, err)
		return
	}
	s.saveStation(w, r, old.ID, old.CreatedAt, http.StatusOK)
}

func (s *Server) deleteStation(w http.ResponseWriter, r *http.Request) {
	if err := s.Stations.Delete(r.PathValue("id")); err != nil {
		s.fail(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// resetStation starts every collection over, from now.
func (s *Server) resetStation(w http.ResponseWriter, r *http.Request) {
	x, err := s.Store.Station(r.PathValue("id"))
	if err == nil {
		err = s.Stations.Save(x, true)
	}
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, stationView{x, s.Stations.Status(x.ID)})
}

// searchLibrary shows what a collection's search finds, while it's being written.
func (s *Server) searchLibrary(w http.ResponseWriter, r *http.Request) {
	items, err := s.Library.Search(r.URL.Query().Get("q"))
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	total := 0.0
	for _, x := range items {
		total += x.Seconds
	}
	sample := []library.Item{}
	for i := 0; i < len(items) && i < 12; i++ {
		x := items[i]
		x.Overview, x.Path, x.Remote, x.Chapters = "", "", "", nil
		sample = append(sample, x)
	}
	out := map[string]any{"count": len(items), "seconds": total, "sample": sample}
	if start := r.URL.Query().Get("start"); start != "" {
		x, ok := library.FindStart(items, start)
		out["startFound"] = ok
		out["start"] = map[string]any{"show": x.Show, "season": x.Season, "episode": x.Episode, "title": x.Title}
	}
	writeJSON(w, http.StatusOK, out)
}
