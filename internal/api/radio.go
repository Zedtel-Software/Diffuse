package api

import (
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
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

// listRadio offers the stations of the site at RadioURL. "enabled" is false without one.
func (s *Server) listRadio(w http.ResponseWriter, r *http.Request) {
	if s.RadioURL == "" {
		writeJSON(w, http.StatusOK, map[string]any{"enabled": false, "stations": []radioStation{}})
		return
	}
	req, err := http.NewRequestWithContext(r.Context(), http.MethodGet, strings.TrimRight(s.RadioURL, "/")+"/stations.json", nil)
	var dir radioDirectory
	if err == nil {
		var res *http.Response
		if res, err = s.Fetch.Do(req); err == nil {
			defer res.Body.Close()
			err = json.NewDecoder(res.Body).Decode(&dir)
		}
	}
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]any{"error": "The station list couldn't be read."})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"enabled": true, "stations": dir.stations()})
}
