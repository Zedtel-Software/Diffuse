package api

import (
	"context"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"

	"github.com/Zedtel-Software/diffuse/internal/store"
)

type radioStation struct {
	Name  string `json:"name"`
	Genre string `json:"genre"`
	URL   string `json:"url"`
	// Kind is the section: "terrestrial", "web" or "cu".
	Kind string `json:"kind"`
}

type radioEntry struct {
	Name, Genre, URL, Site, Mod string
	MHz                         float64
}

// radioDirectory is a station site's stations.json.
type radioDirectory struct {
	Sites                map[string]struct{ Name, Stream string }
	Terrestrial, Web, Cu []radioEntry
}

func (d radioDirectory) stations() []radioStation {
	out := []radioStation{}
	for _, group := range []struct {
		kind    string
		entries []radioEntry
	}{{"web", d.Web}, {"cu", d.Cu}} {
		for _, e := range group.entries {
			if strings.HasPrefix(e.URL, "http") {
				out = append(out, radioStation{e.Name, e.Genre, e.URL, group.kind})
			}
		}
	}
	for _, e := range d.Terrestrial {
		site := d.Sites[e.Site]
		if site.Stream == "" || e.MHz == 0 {
			continue
		}
		mod, mhz := e.Mod, strconv.FormatFloat(e.MHz, 'f', -1, 64)
		if mod == "" {
			mod = "wfm"
		}
		url := strings.TrimRight(site.Stream, "/") + "/tune?mhz=" + mhz + "&mod=" + mod
		out = append(out, radioStation{e.Name, site.Name + " · " + mhz, url, "terrestrial"})
	}
	return out
}

// listRadio offers the stations of the site at RadioURL and of the radio providers. "enabled" is
// false without any.
func (s *Server) listRadio(w http.ResponseWriter, r *http.Request) {
	var sites []string
	if s.RadioURL != "" {
		sites = append(sites, s.RadioURL)
	}
	for _, p := range s.Store.Providers(store.ProviderRadio) {
		if (p.Everyone || person(r).Admin) && strings.TrimRight(p.URL, "/") != strings.TrimRight(s.RadioURL, "/") {
			sites = append(sites, p.URL)
		}
	}
	stations, failed := []radioStation{}, 0
	for _, site := range sites {
		list, err := s.radioSite(r.Context(), site)
		if err != nil {
			failed++
			continue
		}
		stations = append(stations, list...)
	}
	if len(sites) > 0 && failed == len(sites) {
		writeJSON(w, http.StatusBadGateway, map[string]any{"error": "The station list couldn't be read."})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"enabled": len(sites) > 0, "stations": stations})
}

func (s *Server) radioSite(ctx context.Context, site string) ([]radioStation, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(site, "/")+"/stations.json", nil)
	if err != nil {
		return nil, err
	}
	res, err := s.Fetch.Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	var dir radioDirectory
	if err := json.NewDecoder(res.Body).Decode(&dir); err != nil {
		return nil, err
	}
	return dir.stations(), nil
}
