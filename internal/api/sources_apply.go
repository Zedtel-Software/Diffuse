package api

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/Zedtel-Software/diffuse/internal/m3u"
	"github.com/Zedtel-Software/diffuse/internal/xmltv"
)

var applying sync.Mutex

// ApplySources makes the saved TV links Diffuse's own channels and guide, so what an app saved
// shows up here and on every device.
func (s *Server) ApplySources() {
	applying.Lock()
	defer applying.Unlock()
	data, err := os.ReadFile(s.SourcesFile)
	if err != nil {
		return
	}
	var saved struct {
		IPTV *struct{ Playlist, Guide string } `json:"iptv"`
	}
	if json.Unmarshal(data, &saved) != nil || saved.IPTV == nil || !isWeb(saved.IPTV.Playlist) {
		return
	}
	// Errors are not logged with the address: playlist links often carry a sign-in.
	body, err := s.fetchSaved(saved.IPTV.Playlist)
	if err != nil {
		s.Log.Warn("couldn't fetch the saved playlist")
		return
	}
	playlist, err := io.ReadAll(body)
	body.Close()
	if err != nil {
		s.Log.Warn("couldn't read the saved playlist")
		return
	}
	channels, err := m3u.Parse(bytes.NewReader(playlist))
	if err != nil || len(channels) == 0 {
		s.Log.Warn("couldn't read the saved playlist")
		return
	}
	if err := s.Store.ReplaceChannels("m3u", channels); err != nil {
		s.Log.Error("saving channels", "err", err)
		return
	}
	s.Log.Info("imported the saved playlist", "channels", len(channels))
	guide := saved.IPTV.Guide
	if guide == "" {
		guide = guideIn(playlist) // the apps leave it empty when the playlist names one
	}
	if !isWeb(guide) {
		return
	}
	body, err = s.fetchSaved(guide)
	if err != nil {
		s.Log.Warn("couldn't fetch the saved guide")
		return
	}
	defer body.Close()
	g, err := xmltv.Parse(body)
	if err != nil {
		s.Log.Warn("couldn't read the saved guide")
		return
	}
	matched, err := s.replaceGuide(&g)
	if err != nil {
		s.Log.Error("saving the guide", "err", err)
		return
	}
	s.Log.Info("imported the saved guide", "programmes", len(g.Programmes), "matched", matched)
}

// KeepSourcesFresh imports at start-up and then often enough that the guide doesn't run out.
func (s *Server) KeepSourcesFresh(ctx context.Context) {
	tick := time.NewTicker(6 * time.Hour)
	defer tick.Stop()
	for {
		s.ApplySources()
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

var guideAttribute = regexp.MustCompile(`(?:url-tvg|x-tvg-url)="([^",]+)`)

// guideIn finds the guide address in a playlist's header line.
func guideIn(playlist []byte) string {
	header, _, _ := bytes.Cut(playlist, []byte("\n"))
	if m := guideAttribute.FindSubmatch(header); m != nil {
		return string(m[1])
	}
	return ""
}

func isWeb(address string) bool {
	return strings.HasPrefix(address, "http://") || strings.HasPrefix(address, "https://")
}

func (s *Server) fetchSaved(address string) (body interface {
	Read([]byte) (int, error)
	Close() error
}, err error) {
	req, err := http.NewRequest(http.MethodPost, "/", strings.NewReader(mustJSON(map[string]string{"url": address})))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	return s.readSource(req)
}

func mustJSON(v any) string {
	data, _ := json.Marshal(v)
	return string(data)
}
