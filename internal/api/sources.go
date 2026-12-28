package api

import (
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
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

func (s *Server) getSources(w http.ResponseWriter, _ *http.Request) {
	s.serveSaved(w, s.SourcesFile, "{}")
}

func (s *Server) putSources(w http.ResponseWriter, r *http.Request) {
	s.keepSaved(w, r, s.SourcesFile, &map[string]any{}, "expected a JSON object")
}

// The household's profiles (names, pictures, kids mode) sit beside the sources.
func (s *Server) getProfiles(w http.ResponseWriter, _ *http.Request) {
	s.serveSaved(w, s.profilesFile(), "[]")
}

func (s *Server) putProfiles(w http.ResponseWriter, r *http.Request) {
	s.keepSaved(w, r, s.profilesFile(), &[]map[string]any{}, "expected a list of profiles")
}

func (s *Server) profilesFile() string {
	return filepath.Join(filepath.Dir(s.SourcesFile), "app-profiles.json")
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

func (s *Server) keepSaved(w http.ResponseWriter, r *http.Request, path string, shape any, complaint string) {
	if !s.sourcesAllowed(w) {
		return
	}
	data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 4<<20))
	if err != nil || json.Unmarshal(data, shape) != nil {
		writeError(w, http.StatusBadRequest, complaint)
		return
	}
	tmp := path + ".tmp"
	if err = os.WriteFile(tmp, data, 0o600); err == nil {
		err = os.Rename(tmp, path)
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "couldn't save")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"saved": true})
}
