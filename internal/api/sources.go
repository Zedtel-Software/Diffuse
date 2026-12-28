package api

import (
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
)

// The apps' other sources (Jellyfin, books, podcasts, TV links, radio), saved by one device
// so the next one only has to sign in here. It holds their credentials: the file is private,
// and a server without a password won't keep or hand out any.
func (s *Server) sourcesAllowed(w http.ResponseWriter) bool {
	if s.SourcesFile == "" || s.Auth == nil || s.Auth.Open() {
		writeError(w, http.StatusForbidden, "set a password on this server before saving sources to it")
		return false
	}
	return true
}

// getSources is what the apps connect to: the providers set up here, reached through Diffuse,
// and for administrators whatever else a device saved.
func (s *Server) getSources(w http.ResponseWriter, r *http.Request) {
	if !s.sourcesAllowed(w) {
		return
	}
	out := map[string]any{}
	if person(r).Admin {
		if data, err := os.ReadFile(s.SourcesFile); err == nil {
			_ = json.Unmarshal(data, &out)
		}
	}
	// A device that is connected through Diffuse may have saved exactly that.
	for kind, v := range out {
		if m, ok := v.(map[string]any); ok {
			if at, _ := m["url"].(string); strings.Contains(at, "/api/v1/connect/") {
				delete(out, kind)
			}
		}
	}
	for kind, v := range s.connected(r) {
		out[kind] = v
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) putSources(w http.ResponseWriter, r *http.Request) {
	if s.keepSaved(w, r, s.SourcesFile, &map[string]any{}, "expected a JSON object") {
		go s.ApplySources()
	}
}

// The household's profiles (names, pictures, kids mode) sit beside the sources.
func (s *Server) getProfiles(w http.ResponseWriter, r *http.Request) {
	s.serveSaved(w, s.profilesFile(r), "[]")
}

func (s *Server) putProfiles(w http.ResponseWriter, r *http.Request) {
	s.keepSaved(w, r, s.profilesFile(r), &[]map[string]any{}, "expected a list of profiles")
}

// Each account has its own; the server's password shares one set.
func (s *Server) profilesFile(r *http.Request) string {
	name := "app-profiles.json"
	if id := person(r).Account.ID; id != "" {
		name = "app-profiles-" + filepath.Base(id) + ".json"
	}
	return filepath.Join(filepath.Dir(s.SourcesFile), name)
}

func (s *Server) serveSaved(w http.ResponseWriter, path, empty string) {
	if !s.sourcesAllowed(w) {
		return
	}
	data, err := os.ReadFile(path)
	if err != nil {
		data = []byte(empty)
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.Write(data)
}

func (s *Server) keepSaved(w http.ResponseWriter, r *http.Request, path string, shape any, complaint string) bool {
	if !s.sourcesAllowed(w) {
		return false
	}
	data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 4<<20))
	if err != nil || json.Unmarshal(data, shape) != nil {
		writeError(w, http.StatusBadRequest, complaint)
		return false
	}
	tmp := path + ".tmp"
	if err = os.WriteFile(tmp, data, 0o600); err == nil {
		err = os.Rename(tmp, path)
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "couldn't save")
		return false
	}
	writeJSON(w, http.StatusOK, map[string]any{"saved": true})
	return true
}
