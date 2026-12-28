// Package api is the Diffuse HTTP API (JSON under /api/v1) and the web admin.
package api

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Zedtel-Software/diffuse/internal/auth"
	"github.com/Zedtel-Software/diffuse/internal/dvr"
	"github.com/Zedtel-Software/diffuse/internal/egress"
	"github.com/Zedtel-Software/diffuse/internal/export"
	"github.com/Zedtel-Software/diffuse/internal/library"
	"github.com/Zedtel-Software/diffuse/internal/logs"
	"github.com/Zedtel-Software/diffuse/internal/m3u"
	"github.com/Zedtel-Software/diffuse/internal/provider"
	"github.com/Zedtel-Software/diffuse/internal/push"
	"github.com/Zedtel-Software/diffuse/internal/quotes"
	"github.com/Zedtel-Software/diffuse/internal/relay"
	"github.com/Zedtel-Software/diffuse/internal/station"
	"github.com/Zedtel-Software/diffuse/internal/storage"
	"github.com/Zedtel-Software/diffuse/internal/store"
	"github.com/Zedtel-Software/diffuse/internal/xmltv"
)

// Version of the server.
const Version = "0.2.2"

// Server wires HTTP handlers to the engine.
type Server struct {
	Name    string
	Store   *store.Store
	Engine  *dvr.Engine
	Auth    *auth.Auth
	Storage *storage.Manager
	Logs    *logs.Buffer
	Log     *slog.Logger
	Web     fs.FS // embedded admin; nil disables it
	Fetch   *http.Client
	// VPN exits (nil disables them).
	Egress *egress.Manager
	Relay  *relay.Relay
	// PublicURL is where the apps reach the server away from home ("" = only on the LAN).
	PublicURL string
	// HTTPSPort is the HTTPS listener's port (0 = no HTTPS).
	HTTPSPort int
	// Push sends notifications about recordings (nil: none).
	Push *push.Notifier
	// Quotes searches film and show subtitles (nil: not set up).
	Quotes atomic.Pointer[quotes.Index]
	// RadioURL is a station site whose stations.json is offered to apps.
	RadioURL string
	// SourcesFile keeps the apps' saved sources ("": not offered).
	SourcesFile string
	// Providers, Library and Stations: what Diffuse is connected to and the channels it builds.
	Providers *provider.Hub
	Library   *library.Library
	Stations  *station.Manager

	events *broadcaster
}

// Handler builds the router.
func (s *Server) Handler() http.Handler {
	if s.Fetch == nil {
		s.Fetch = &http.Client{Timeout: 60 * time.Second}
	}
	s.events = newBroadcaster()
	mux := http.NewServeMux()

	// Public
	mux.HandleFunc("GET /api/v1/status", s.status)
	mux.HandleFunc("POST /api/v1/login", s.login)

	// Signed in
	h := func(pattern string, fn http.HandlerFunc) { mux.Handle(pattern, s.requireAuth(fn)) }
	// Administrators only
	a := func(pattern string, fn http.HandlerFunc) { mux.Handle(pattern, s.requireAdmin(fn)) }
	h("POST /api/v1/logout", s.logout)

	h("GET /api/v1/channels", s.listChannels)
	a("POST /api/v1/channels", s.addChannel)
	a("DELETE /api/v1/channels/{id}", s.deleteChannel)
	a("POST /api/v1/channels/import", s.importChannels)
	a("PUT /api/v1/channels/exit", s.setChannelExit)

	h("GET /api/v1/exits", s.listExits)
	a("POST /api/v1/exits", s.createExit)
	a("PATCH /api/v1/exits/{id}", s.updateExit)
	a("DELETE /api/v1/exits/{id}", s.deleteExit)
	a("POST /api/v1/exits/{id}/check", s.checkExit)
	h("GET /api/v1/relay", s.relay)

	h("GET /api/v1/quotes", s.searchQuotes)
	h("GET /api/v1/radio", s.listRadio)
	h("GET /api/v1/sources", s.getSources)
	a("PUT /api/v1/sources", s.putSources)
	h("GET /api/v1/profiles", s.getProfiles)
	h("PUT /api/v1/profiles", s.putProfiles)
	h("GET /api/v1/guide", s.guide)
	a("POST /api/v1/guide/import", s.importGuide)

	h("GET /api/v1/recordings", s.listRecordings)
	h("POST /api/v1/recordings", s.createRecording)
	h("GET /api/v1/recordings/{id}", s.getRecording)
	h("PATCH /api/v1/recordings/{id}", s.updateRecording)
	h("DELETE /api/v1/recordings/{id}", s.deleteRecording)
	h("POST /api/v1/recordings/{id}/stop", s.stopRecording)
	h("POST /api/v1/recordings/{id}/cancel", s.cancelRecording)
	h("POST /api/v1/recordings/{id}/commercials", s.rerunCommercials)
	h("GET /api/v1/recordings/{id}/hls/{file}", s.hls)
	h("POST /api/v1/recordings/{id}/exports", s.createExport)
	h("GET /api/v1/recordings/{id}/exports", s.listExports)

	h("GET /api/v1/exports/{id}", s.getExport)
	h("GET /api/v1/exports/{id}/download", s.downloadExport)

	h("GET /api/v1/series", s.listSeries)
	h("POST /api/v1/series", s.createSeries)
	h("PATCH /api/v1/series/{id}", s.updateSeries)
	h("DELETE /api/v1/series/{id}", s.cancelSeries)

	h("POST /api/v1/live", s.watchLive)
	h("GET /api/v1/live", s.listLive)
	h("GET /api/v1/live/{id}", s.getLive)
	h("DELETE /api/v1/live/{id}", s.leaveLive)
	h("GET /api/v1/live/{id}/hls/{file}", s.liveHLS)

	h("GET /api/v1/conflicts", s.conflicts)
	h("GET /api/v1/storage", s.listStorage)
	a("PUT /api/v1/storage/active", s.setActiveStorage)
	a("POST /api/v1/storage", s.addStorage)
	a("GET /api/v1/storage/rclone", s.rcloneInfo)
	a("POST /api/v1/storage/{id}/check", s.checkStorage)
	a("DELETE /api/v1/storage/{id}", s.deleteStorage)

	h("GET /api/v1/devices", s.listDevices)
	h("POST /api/v1/devices", s.registerDevice)
	h("DELETE /api/v1/devices/{token}", s.deleteDevice)
	h("POST /api/v1/devices/{token}/test", s.testDevice)

	a("GET /api/v1/logs", s.listLogs)
	a("GET /api/v1/logs/stream", s.streamLogs)
	h("GET /api/v1/events", s.streamEvents)

	if s.Providers != nil {
		a("GET /api/v1/providers", s.listProviders)
		a("POST /api/v1/providers", s.createProvider)
		a("PATCH /api/v1/providers/{id}", s.updateProvider)
		a("DELETE /api/v1/providers/{id}", s.deleteProvider)
		a("POST /api/v1/providers/{id}/refresh", s.refreshProvider)
		for _, method := range []string{"GET", "POST", "PUT", "PATCH", "DELETE"} {
			mux.HandleFunc(method+" /api/v1/connect/{id}/{path...}", s.connect) // checks the token itself
		}
	}
	a("GET /api/v1/accounts", s.listAccounts)
	a("POST /api/v1/accounts", s.createAccount)
	a("PATCH /api/v1/accounts/{id}", s.updateAccount)
	a("DELETE /api/v1/accounts/{id}", s.deleteAccount)
	a("PUT /api/v1/packages", s.putPackages)
	if s.Stations != nil {
		a("GET /api/v1/stations", s.listStations)
		a("POST /api/v1/stations", s.createStation)
		a("PUT /api/v1/stations/{id}", s.updateStation)
		a("DELETE /api/v1/stations/{id}", s.deleteStation)
		a("POST /api/v1/stations/{id}/reset", s.resetStation)
		a("GET /api/v1/library/search", s.searchLibrary)
	}
	h("GET /api/v1/playlist", s.playlistLinks)
	h("POST /api/v1/playlist/reset", s.resetPlaylistKey)
	// For other players, opened with ?key=
	mux.HandleFunc("GET /iptv/channels.m3u", s.iptvPlaylist)
	mux.HandleFunc("GET /iptv/xmltv.xml", s.iptvGuide)
	mux.HandleFunc("GET /iptv/channel/{file}", s.iptvStream)

	if s.Web != nil {
		mux.Handle("GET /", http.FileServerFS(s.Web))
	}
	return s.logRequests(s.localOnly(mux))
}

// RecordingChanged pushes a recording update to /api/v1/events subscribers.
func (s *Server) RecordingChanged(r store.Recording) {
	if s.events != nil {
		s.events.send(r)
	}
	s.Push.RecordingChanged(r)
}

// MARK: Middleware

type statusWriter struct {
	http.ResponseWriter
	code int
}

func (w *statusWriter) WriteHeader(code int) { w.code = code; w.ResponseWriter.WriteHeader(code) }

func (w *statusWriter) Flush() {
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (s *Server) logRequests(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		sw := &statusWriter{ResponseWriter: w, code: 200}
		next.ServeHTTP(sw, r)
		// Segment fetches are constant during playback; keep them at debug.
		level := slog.LevelInfo
		if strings.Contains(r.URL.Path, "/hls/") || strings.HasSuffix(r.URL.Path, "/stream") || strings.HasSuffix(r.URL.Path, "/events") {
			level = slog.LevelDebug
		}
		s.Log.Log(r.Context(), level, "http", "method", r.Method, "path", logs.Redact(r.URL.RequestURI()), "status", sw.code, "ms", time.Since(start).Milliseconds())
	})
}

// MARK: Helpers

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	_ = enc.Encode(v)
}

func writeError(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, map[string]string{"error": msg})
}

func decode(r *http.Request, v any) error {
	dec := json.NewDecoder(io.LimitReader(r.Body, 1<<20))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return fmt.Errorf("invalid JSON: %w", err)
	}
	return nil
}

func (s *Server) fail(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, store.ErrNotFound):
		writeError(w, http.StatusNotFound, "not found")
	case errors.Is(err, dvr.ErrInvalid):
		writeError(w, http.StatusBadRequest, err.Error())
	case errors.Is(err, dvr.ErrState):
		writeError(w, http.StatusConflict, err.Error())
	default:
		s.Log.Error("request failed", "err", err.Error())
		writeError(w, http.StatusInternalServerError, err.Error())
	}
}

// readSource returns the request body, or the contents of {"url": "..."} fetched by the server.
func (s *Server) readSource(r *http.Request) (io.ReadCloser, error) {
	ct := r.Header.Get("Content-Type")
	if strings.HasPrefix(ct, "application/json") {
		var req struct {
			URL string `json:"url"`
		}
		if err := decode(r, &req); err != nil {
			return nil, err
		}
		if !strings.HasPrefix(req.URL, "http://") && !strings.HasPrefix(req.URL, "https://") {
			return nil, fmt.Errorf("url must be http or https")
		}
		resp, err := s.Fetch.Get(req.URL)
		if err != nil {
			return nil, err
		}
		if resp.StatusCode != http.StatusOK {
			resp.Body.Close()
			return nil, fmt.Errorf("fetching %s: %s", req.URL, resp.Status)
		}
		return struct {
			io.Reader
			io.Closer
		}{io.LimitReader(resp.Body, 200<<20), resp.Body}, nil
	}
	return io.NopCloser(io.LimitReader(r.Body, 200<<20)), nil
}

// MARK: Status & auth

func (s *Server) status(w http.ResponseWriter, r *http.Request) {
	signedIn := s.Auth.Valid(auth.TokenFrom(r))
	body := map[string]any{
		"name":             s.Name,
		"id":               s.Store.ServerID(),
		"product":          "Diffuse",
		"version":          Version,
		"passwordRequired": !s.Auth.Open(),
		"signedIn":         signedIn,
		// People can sign in with their own name.
		"accounts": s.hasAccounts(),
	}
	if signedIn {
		me, _ := s.Auth.Who(auth.TokenFrom(r))
		body["account"] = map[string]any{"id": me.Account.ID, "name": me.Account.Name, "admin": me.Admin, "packages": nonNil(me.Account.Packages)}
		body["tuners"] = s.Engine.Tuners()
		body["recordingNow"] = s.Engine.Active()
		body["busyTuners"] = s.Engine.BusyTuners()
		body["liveNow"] = len(s.liveFor(me))
		if me.Admin {
			body["storage"] = s.Storage.Describe()
		}
		body["exportFormats"] = export.Formats
		body["exits"] = len(s.Store.Exits())
		body["vpnExits"] = s.Egress != nil
		if s.PublicURL != "" {
			body["publicUrl"] = s.PublicURL
		}
		if s.HTTPSPort != 0 {
			body["httpsPort"] = s.HTTPSPort
		}
		// Whether the server can send push notifications to the apps.
		body["pushNotifications"] = s.Push != nil && s.Push.Sender != nil
	}
	writeJSON(w, http.StatusOK, body)
}

func (s *Server) login(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Username string `json:"username"`
		Password string `json:"password"`
		Client   string `json:"client"`
	}
	if err := decode(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	var session store.Session
	var err error
	if strings.TrimSpace(req.Username) != "" {
		session, err = s.Auth.LoginAs(r.Context(), req.Username, req.Password, req.Client, auth.ClientIP(r))
	} else {
		session, err = s.Auth.Login(req.Password, req.Client, auth.ClientIP(r))
	}
	switch {
	case errors.Is(err, auth.ErrRateLimited):
		w.Header().Set("Retry-After", "60")
		writeError(w, http.StatusTooManyRequests, err.Error())
		return
	case errors.Is(err, auth.ErrWrongPassword):
		writeError(w, http.StatusUnauthorized, err.Error())
		return
	case err != nil:
		writeError(w, http.StatusBadGateway, "couldn't sign in: "+err.Error())
		return
	}
	expires := session.CreatedAt.Add(auth.SessionLifetime)
	http.SetCookie(w, &http.Cookie{Name: "transfuse_session", Value: session.Token, Path: "/", Expires: expires, HttpOnly: true,
		SameSite: http.SameSiteLaxMode, Secure: r.TLS != nil})
	s.Log.Info("signed in", "account", req.Username, "client", req.Client, "ip", auth.ClientIP(r))
	writeJSON(w, http.StatusOK, map[string]any{"token": session.Token, "expiresAt": expires})
}

func (s *Server) logout(w http.ResponseWriter, r *http.Request) {
	_ = s.Auth.Logout(auth.TokenFrom(r))
	http.SetCookie(w, &http.Cookie{Name: "transfuse_session", Value: "", Path: "/", MaxAge: -1})
	w.WriteHeader(http.StatusNoContent)
}

// MARK: Channels & guide

func (s *Server) listChannels(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, s.channelsFor(person(r)))
}

func (s *Server) addChannel(w http.ResponseWriter, r *http.Request) {
	var c store.Channel
	if err := decode(r, &c); err != nil || strings.TrimSpace(c.StreamURL) == "" || strings.TrimSpace(c.Name) == "" {
		writeError(w, http.StatusBadRequest, "name and streamUrl are required")
		return
	}
	if c.ID == "" {
		c.ID = store.NewID()
	}
	c.Source = "manual"
	if err := s.Store.PutChannel(c); err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, c)
}

func (s *Server) deleteChannel(w http.ResponseWriter, r *http.Request) {
	if c, err := s.Store.Channel(r.PathValue("id")); err == nil && c.Source != "m3u" && c.Source != "manual" {
		writeError(w, http.StatusConflict, "this channel comes from a provider or the channel builder; change it there")
		return
	}
	if err := s.Store.DeleteChannel(r.PathValue("id")); err != nil {
		s.fail(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) importChannels(w http.ResponseWriter, r *http.Request) {
	src, err := s.readSource(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	defer src.Close()
	channels, err := m3u.Parse(src)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := s.Store.ReplaceChannels("m3u", channels); err != nil {
		s.fail(w, err)
		return
	}
	s.Log.Info("imported M3U playlist", "channels", len(channels))
	writeJSON(w, http.StatusOK, map[string]any{"imported": len(channels), "channels": s.Store.Channels()})
}

func (s *Server) guide(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	from, to := time.Now().Add(-3*time.Hour), time.Now().Add(24*time.Hour)
	if v := q.Get("from"); v != "" {
		t, err := time.Parse(time.RFC3339, v)
		if err != nil {
			writeError(w, http.StatusBadRequest, "from must be RFC 3339")
			return
		}
		from = t
	}
	if v := q.Get("to"); v != "" {
		t, err := time.Parse(time.RFC3339, v)
		if err != nil {
			writeError(w, http.StatusBadRequest, "to must be RFC 3339")
			return
		}
		to = t
	}
	writeJSON(w, http.StatusOK, s.guideFor(person(r), q.Get("channel"), from, to))
}

// replaceGuide stores a parsed guide, mapping XMLTV channel ids (tvg-id) onto ours where we can.
func (s *Server) replaceGuide(g *xmltv.Guide) (int, error) {
	byTVG := map[string]string{}
	for _, c := range s.Store.Channels() {
		if c.TVGID != "" {
			byTVG[c.TVGID] = c.ID
		}
	}
	matched := 0
	for i := range g.Programmes {
		if id, ok := byTVG[g.Programmes[i].ChannelID]; ok {
			g.Programmes[i].ChannelID = id
			matched++
		}
	}
	return matched, s.Store.ReplaceGuide(map[string][]store.Programme{"": g.Programmes}, time.Now().Add(-6*time.Hour))
}

func (s *Server) importGuide(w http.ResponseWriter, r *http.Request) {
	src, err := s.readSource(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	defer src.Close()
	g, err := xmltv.Parse(src)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	matched, err := s.replaceGuide(&g)
	if err != nil {
		s.fail(w, err)
		return
	}
	s.Log.Info("imported XMLTV guide", "programmes", len(g.Programmes), "matched", matched)
	writeJSON(w, http.StatusOK, map[string]int{"programmes": len(g.Programmes), "matchedToChannels": matched})
}

// MARK: Recordings

// recordingView adds links the apps need.
type recordingView struct {
	store.Recording
	PlaylistURL string `json:"playlistUrl,omitempty"`
}

func view(r store.Recording) recordingView {
	v := recordingView{Recording: r}
	if r.Status == store.StatusRecording || r.Status == store.StatusCompleted || r.Status == store.StatusStopped {
		v.PlaylistURL = "/api/v1/recordings/" + r.ID + "/hls/index.m3u8"
	}
	return v
}

func (s *Server) listRecordings(w http.ResponseWriter, r *http.Request) {
	var statuses []store.Status
	if v := r.URL.Query().Get("status"); v != "" {
		for _, part := range strings.Split(v, ",") {
			statuses = append(statuses, store.Status(strings.TrimSpace(part)))
		}
	}
	me := person(r)
	profile, filter := r.URL.Query()["profile"]
	out := []recordingView{}
	for _, x := range s.Store.Recordings(statuses...) {
		if (!filter || forProfile(x.Profile, profile[0])) && s.mayRecording(me, x) {
			out = append(out, viewFor(me, x))
		}
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) createRecording(w http.ResponseWriter, r *http.Request) {
	var req dvr.NewRecording
	if err := decode(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	me := person(r)
	if !s.mayRecord(w, me, req.ChannelID, req.StreamURL, req.ProgrammeID) {
		return
	}
	req.Account = me.Account.ID
	rec, conflicts, err := s.Engine.Schedule(req)
	if errors.Is(err, dvr.ErrConflict) {
		writeJSON(w, http.StatusConflict, map[string]any{"error": "all tuners are in use at that time", "conflicts": conflicts, "tuners": s.Engine.Tuners()})
		return
	}
	if err != nil {
		s.fail(w, err)
		return
	}
	s.RecordingChanged(rec)
	writeJSON(w, http.StatusCreated, viewFor(me, rec))
}

func (s *Server) getRecording(w http.ResponseWriter, r *http.Request) {
	rec, ok := s.recordingFor(w, r, false)
	if !ok {
		return
	}
	writeJSON(w, http.StatusOK, viewFor(person(r), rec))
}

func (s *Server) updateRecording(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.recordingFor(w, r, true); !ok {
		return
	}
	var p dvr.Patch
	if err := decode(r, &p); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	rec, err := s.Engine.Update(r.PathValue("id"), p)
	if err != nil {
		s.fail(w, err)
		return
	}
	s.RecordingChanged(rec)
	writeJSON(w, http.StatusOK, viewFor(person(r), rec))
}

func (s *Server) deleteRecording(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.recordingFor(w, r, true); !ok {
		return
	}
	if err := s.Engine.Delete(r.PathValue("id")); err != nil {
		s.fail(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) stopRecording(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.recordingFor(w, r, true); !ok {
		return
	}
	rec, err := s.Engine.Stop(r.PathValue("id"))
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, viewFor(person(r), rec))
}

func (s *Server) cancelRecording(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.recordingFor(w, r, true); !ok {
		return
	}
	rec, err := s.Engine.Cancel(r.PathValue("id"))
	if err != nil {
		s.fail(w, err)
		return
	}
	s.RecordingChanged(rec)
	writeJSON(w, http.StatusOK, viewFor(person(r), rec))
}

func (s *Server) rerunCommercials(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.recordingFor(w, r, true); !ok {
		return
	}
	if err := s.Engine.RerunCommercials(r.PathValue("id")); err != nil {
		s.fail(w, err)
		return
	}
	w.WriteHeader(http.StatusAccepted)
}

// hls serves the playlist (with the token carried onto segment URLs) and segments.
// Recordings still in progress have an EVENT playlist without ENDLIST, so players
// show a timeline that keeps growing.
func (s *Server) hls(w http.ResponseWriter, r *http.Request) {
	rec, ok := s.recordingFor(w, r, false)
	if !ok {
		return
	}
	serveHLS(w, r, s.Engine.Dir(rec), r.PathValue("file"))
}

// serveHLS serves index.m3u8 (carrying ?token= onto segment URLs) and seg_*.ts from dir.
func serveHLS(w http.ResponseWriter, r *http.Request, dir, file string) {
	if file != "index.m3u8" && !(strings.HasPrefix(file, "seg_") && strings.HasSuffix(file, ".ts")) || strings.ContainsAny(file, "/\\") {
		writeError(w, http.StatusNotFound, "not found")
		return
	}
	path := filepath.Join(dir, file)
	if file != "index.m3u8" {
		w.Header().Set("Content-Type", "video/mp2t")
		w.Header().Set("Cache-Control", "max-age=86400")
		http.ServeFile(w, r, path)
		return
	}
	f, err := os.Open(path)
	if err != nil {
		writeError(w, http.StatusNotFound, "no video yet")
		return
	}
	defer f.Close()
	token := r.URL.Query().Get("token")
	w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
	w.Header().Set("Cache-Control", "no-cache")
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		line := scanner.Text()
		if token != "" && strings.HasSuffix(line, ".ts") && !strings.HasPrefix(line, "#") {
			line += "?token=" + token
		}
		fmt.Fprintln(w, line)
	}
}

// MARK: Live TV

type liveView struct {
	dvr.LiveSession
	Viewer      string `json:"viewer,omitempty"`
	PlaylistURL string `json:"playlistUrl"`
}

func liveJSON(x dvr.LiveSession, viewer string) liveView {
	return liveView{LiveSession: x, Viewer: viewer, PlaylistURL: "/api/v1/live/" + x.ID + "/hls/index.m3u8"}
}

func (s *Server) liveError(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, dvr.ErrNoTuner):
		writeJSON(w, http.StatusConflict, map[string]any{"error": err.Error(), "tuners": s.Engine.Tuners(), "live": nonNil(s.liveFor(person(r))),
			"recording": s.recordingsFor(person(r), store.StatusRecording)})
	case errors.Is(err, dvr.ErrLiveEnded):
		writeError(w, http.StatusGone, err.Error())
	case errors.Is(err, dvr.ErrLiveStart):
		writeError(w, http.StatusGatewayTimeout, err.Error())
	default:
		s.fail(w, err)
	}
}

// watchLive joins or starts a channel's live session. The response's viewer id is used for
// keepalives (GET /live/{id}?viewer=) and to leave (DELETE /live/{id}?viewer=).
func (s *Server) watchLive(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ChannelID string `json:"channelId"`
	}
	if err := decode(r, &req); err != nil || req.ChannelID == "" {
		writeError(w, http.StatusBadRequest, "channelId is required")
		return
	}
	if !s.mayChannel(person(r), req.ChannelID) {
		writeError(w, http.StatusNotFound, "not found")
		return
	}
	x, viewer, err := s.Engine.WatchLive(r.Context(), req.ChannelID)
	if err != nil {
		s.liveError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, liveJSON(x, viewer))
}

func (s *Server) listLive(w http.ResponseWriter, r *http.Request) {
	out := []liveView{}
	for _, x := range s.liveFor(person(r)) {
		out = append(out, liveJSON(x, ""))
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) getLive(w http.ResponseWriter, r *http.Request) {
	x, err := s.liveSession(r, r.URL.Query().Get("viewer"))
	if err != nil {
		s.liveError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, liveJSON(x, ""))
}

func (s *Server) leaveLive(w http.ResponseWriter, r *http.Request) {
	if _, err := s.liveSession(r, ""); err != nil {
		s.liveError(w, r, err)
		return
	}
	if r.URL.Query().Get("viewer") == "" && !person(r).Admin {
		writeError(w, http.StatusForbidden, "only an administrator can stop a channel for everyone")
		return
	}
	if err := s.Engine.LeaveLive(r.PathValue("id"), r.URL.Query().Get("viewer")); err != nil {
		s.liveError(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) liveHLS(w http.ResponseWriter, r *http.Request) {
	x, err := s.liveSession(r, "")
	if err != nil {
		s.liveError(w, r, err)
		return
	}
	serveHLS(w, r, s.Engine.LiveDir(x), r.PathValue("file"))
}

// MARK: Exports

func (s *Server) createExport(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.recordingFor(w, r, false); !ok {
		return
	}
	var req struct {
		Format string `json:"format"`
	}
	if err := decode(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	x, err := s.Engine.StartExport(r.PathValue("id"), req.Format)
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusAccepted, exportView(x))
}

func exportView(x store.Export) map[string]any {
	v := map[string]any{"id": x.ID, "recordingId": x.RecordingID, "format": x.Format, "status": x.Status, "bytes": x.Bytes, "createdAt": x.CreatedAt}
	if x.Error != "" {
		v["error"] = x.Error
	}
	if x.Status == "ready" {
		v["downloadUrl"] = "/api/v1/exports/" + x.ID + "/download"
	}
	return v
}

func (s *Server) listExports(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.recordingFor(w, r, false); !ok {
		return
	}
	var out []map[string]any
	for _, x := range s.Store.Exports(r.PathValue("id")) {
		out = append(out, exportView(x))
	}
	if out == nil {
		out = []map[string]any{}
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) getExport(w http.ResponseWriter, r *http.Request) {
	x, err := s.Store.Export(r.PathValue("id"))
	if err == nil {
		if rec, e := s.Store.Recording(x.RecordingID); e != nil || !s.mayRecording(person(r), rec) {
			err = store.ErrNotFound
		}
	}
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, exportView(x))
}

// downloadExport supports Range requests, so downloads resume.
func (s *Server) downloadExport(w http.ResponseWriter, r *http.Request) {
	x, err := s.Store.Export(r.PathValue("id"))
	if err == nil {
		if rec, e := s.Store.Recording(x.RecordingID); e != nil || !s.mayRecording(person(r), rec) {
			err = store.ErrNotFound
		}
	}
	if err != nil {
		s.fail(w, err)
		return
	}
	if x.Status != "ready" {
		writeError(w, http.StatusConflict, "export is "+x.Status)
		return
	}
	f, err := os.Open(x.Path)
	if err != nil {
		writeError(w, http.StatusGone, "export file is missing; start a new export")
		return
	}
	defer f.Close()
	info, _ := f.Stat()
	name := x.ID + export.Extension(x.Format)
	if rec, err := s.Store.Recording(x.RecordingID); err == nil {
		name = rec.Dir + export.Extension(x.Format)
	}
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", name))
	http.ServeContent(w, r, name, info.ModTime(), f)
}

// MARK: Series, conflicts, storage

func (s *Server) listSeries(w http.ResponseWriter, r *http.Request) {
	me := person(r)
	profile, filter := r.URL.Query()["profile"]
	out := []store.Series{}
	for _, x := range s.Store.Series() {
		if (!filter || forProfile(x.Profile, profile[0])) && s.mayChannel(me, x.ChannelID) {
			if !me.Admin {
				x.StreamURL = ""
			}
			out = append(out, x)
		}
	}
	writeJSON(w, http.StatusOK, out)
}

// forProfile: ?profile=Alex lists Alex's recordings and everyone's (no profile).
func forProfile(owner, profile string) bool {
	return owner == "" || strings.EqualFold(owner, strings.TrimSpace(profile))
}

func (s *Server) createSeries(w http.ResponseWriter, r *http.Request) {
	var req dvr.NewSeries
	if err := decode(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	me := person(r)
	if !s.mayRecord(w, me, req.ChannelID, req.StreamURL, "") {
		return
	}
	req.Account = me.Account.ID
	x, err := s.Engine.ScheduleSeries(req)
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, x)
}

func (s *Server) updateSeries(w http.ResponseWriter, r *http.Request) {
	if !s.ownSeries(w, r) {
		return
	}
	var req dvr.SeriesPatch
	if err := decode(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	x, err := s.Engine.UpdateSeries(r.PathValue("id"), req)
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, x)
}

func (s *Server) cancelSeries(w http.ResponseWriter, r *http.Request) {
	if !s.ownSeries(w, r) {
		return
	}
	if err := s.Engine.CancelSeries(r.PathValue("id")); err != nil {
		s.fail(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) conflicts(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"tuners": s.Engine.Tuners(), "conflicts": nonNil(s.Engine.Conflicts())})
}

func nonNil[T any](s []T) []T {
	if s == nil {
		return []T{}
	}
	return s
}

func (s *Server) listStorage(w http.ResponseWriter, r *http.Request) {
	if !person(r).Admin {
		writeJSON(w, http.StatusOK, []any{}) // where things are kept is the administrator's business
		return
	}
	writeJSON(w, http.StatusOK, s.Storage.Describe())
}

func (s *Server) setActiveStorage(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ID string `json:"id"`
	}
	if err := decode(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := s.Storage.SetActive(req.ID); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := s.Store.UpdateSettings(func(x *store.Settings) { x.ActiveTarget = s.Storage.Active().ID }); err != nil {
		s.fail(w, err)
		return
	}
	s.Log.Info("recording storage changed", "target", req.ID)
	writeJSON(w, http.StatusOK, s.Storage.Describe())
}

// MARK: Logs & events

func (s *Server) listLogs(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	limit, _ := strconv.Atoi(q.Get("limit"))
	if limit <= 0 {
		limit = 500
	}
	writeJSON(w, http.StatusOK, nonNil(s.Logs.Query(q.Get("level"), q.Get("q"), limit)))
}

func sse(w http.ResponseWriter) (http.Flusher, bool) {
	f, ok := w.(http.Flusher)
	if !ok {
		writeError(w, http.StatusInternalServerError, "streaming unsupported")
		return nil, false
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.WriteHeader(http.StatusOK)
	f.Flush()
	return f, true
}

func (s *Server) streamLogs(w http.ResponseWriter, r *http.Request) {
	f, ok := sse(w)
	if !ok {
		return
	}
	ch, cancel := s.Logs.Subscribe()
	defer cancel()
	ping := time.NewTicker(25 * time.Second)
	defer ping.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case e := <-ch:
			raw, _ := json.Marshal(e)
			fmt.Fprintf(w, "event: log\ndata: %s\n\n", raw)
			f.Flush()
		case <-ping.C:
			fmt.Fprint(w, ": ping\n\n")
			f.Flush()
		}
	}
}

func (s *Server) streamEvents(w http.ResponseWriter, r *http.Request) {
	me := person(r)
	f, ok := sse(w)
	if !ok {
		return
	}
	ch, cancel := s.events.subscribe()
	defer cancel()
	ping := time.NewTicker(25 * time.Second)
	defer ping.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case rec := <-ch:
			if !s.mayRecording(me, rec) {
				continue
			}
			raw, _ := json.Marshal(viewFor(me, rec))
			fmt.Fprintf(w, "event: recording\ndata: %s\n\n", raw)
			f.Flush()
		case <-ping.C:
			fmt.Fprint(w, ": ping\n\n")
			f.Flush()
		}
	}
}

type broadcaster struct {
	mu   sync.Mutex
	subs map[chan store.Recording]struct{}
}

func newBroadcaster() *broadcaster { return &broadcaster{subs: map[chan store.Recording]struct{}{}} }

func (b *broadcaster) subscribe() (<-chan store.Recording, func()) {
	c := make(chan store.Recording, 32)
	b.mu.Lock()
	b.subs[c] = struct{}{}
	b.mu.Unlock()
	return c, func() {
		b.mu.Lock()
		delete(b.subs, c)
		b.mu.Unlock()
	}
}

func (b *broadcaster) send(r store.Recording) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for c := range b.subs {
		select {
		case c <- r:
		default:
		}
	}
}
