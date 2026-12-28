package api

import (
	"bufio"
	"encoding/xml"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/Zedtel-Software/diffuse/internal/auth"
	"github.com/Zedtel-Software/diffuse/internal/dvr"
	"github.com/Zedtel-Software/diffuse/internal/store"
)

// Every channel as an M3U playlist and XMLTV guide, for Jellyfin and other players. They can't
// sign in, so the links carry a key: the server's (every channel), or an account's own (the
// channels in its packages).

func (s *Server) playlistKey(me auth.Person, fresh bool) (string, error) {
	if me.Account.ID == "" {
		key := s.Store.Settings().PlaylistKey
		if key == "" || fresh {
			key = store.NewToken()
			return key, s.Store.UpdateSettings(func(x *store.Settings) { x.PlaylistKey = key })
		}
		return key, nil
	}
	a, err := s.Store.Account(me.Account.ID)
	if err != nil {
		return "", err
	}
	if a.PlaylistKey == "" || fresh {
		a.PlaylistKey = store.NewToken()
		return a.PlaylistKey, s.Store.PutAccount(a)
	}
	return a.PlaylistKey, nil
}

// personFor is who a key belongs to.
func (s *Server) personFor(key string) (auth.Person, bool) {
	if len(key) < 32 {
		return auth.Person{}, false
	}
	if key == s.Store.Settings().PlaylistKey {
		return auth.Person{Admin: true}, true
	}
	for _, a := range s.Store.Accounts() {
		if a.PlaylistKey == key && !a.Disabled {
			return auth.Person{Account: a, Admin: a.Admin}, true
		}
	}
	return auth.Person{}, false
}

func (s *Server) writeLinks(w http.ResponseWriter, r *http.Request, fresh bool) {
	key, err := s.playlistKey(person(r), fresh)
	if err != nil {
		s.fail(w, err)
		return
	}
	base := s.base(r)
	writeJSON(w, http.StatusOK, map[string]string{"playlist": base + "/iptv/channels.m3u?key=" + key, "guide": base + "/iptv/xmltv.xml?key=" + key})
}

func (s *Server) playlistLinks(w http.ResponseWriter, r *http.Request) { s.writeLinks(w, r, false) }

// resetPlaylistKey makes the old links stop working.
func (s *Server) resetPlaylistKey(w http.ResponseWriter, r *http.Request) { s.writeLinks(w, r, true) }

func (s *Server) keyed(w http.ResponseWriter, r *http.Request) (auth.Person, bool) {
	me, ok := s.personFor(r.URL.Query().Get("key"))
	if !ok {
		http.Error(w, "this link isn't valid any more", http.StatusForbidden)
	}
	return me, ok
}

func guideID(c store.Channel) string { return "diffuse-" + c.ID }

func (s *Server) iptvPlaylist(w http.ResponseWriter, r *http.Request) {
	me, ok := s.keyed(w, r)
	if !ok {
		return
	}
	key, base := r.URL.Query().Get("key"), s.base(r)
	clean := strings.NewReplacer(`"`, "'", "\n", " ", "\r", " ")
	w.Header().Set("Content-Type", "audio/x-mpegurl; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	out := bufio.NewWriter(w)
	defer out.Flush()
	fmt.Fprintf(out, "#EXTM3U url-tvg=\"%s/iptv/xmltv.xml?key=%s\"\n", base, key)
	for _, c := range s.channelsFor(me) {
		fmt.Fprintf(out, "#EXTINF:-1 tvg-id=\"%s\" tvg-chno=\"%s\" tvg-name=\"%s\" tvg-logo=\"%s\" group-title=\"%s\",%s\n", guideID(c), clean.Replace(c.Number),
			clean.Replace(c.Name), clean.Replace(c.Logo), clean.Replace(c.Group), clean.Replace(c.Name))
		fmt.Fprintf(out, "%s/iptv/channel/%s.ts?key=%s\n", base, url.PathEscape(c.ID), key)
	}
}

func (s *Server) iptvGuide(w http.ResponseWriter, r *http.Request) {
	me, ok := s.keyed(w, r)
	if !ok {
		return
	}
	w.Header().Set("Content-Type", "application/xml; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	out := bufio.NewWriter(w)
	defer out.Flush()
	text := func(s string) string {
		var b strings.Builder
		_ = xml.EscapeText(&b, []byte(s))
		return b.String()
	}
	element := func(name, value string) {
		if value != "" {
			fmt.Fprintf(out, "    <%s>%s</%s>\n", name, text(value), strings.Fields(name)[0])
		}
	}
	fmt.Fprint(out, xml.Header+"<tv generator-info-name=\"Diffuse\">\n")
	ids := map[string]string{}
	for _, c := range s.channelsFor(me) {
		ids[c.ID] = guideID(c)
		fmt.Fprintf(out, "  <channel id=\"%s\">\n", text(guideID(c)))
		element("display-name", c.Name)
		element("display-name", c.Number)
		if c.Logo != "" {
			fmt.Fprintf(out, "    <icon src=\"%s\"/>\n", text(c.Logo))
		}
		fmt.Fprint(out, "  </channel>\n")
	}
	const stamp = "20060102150405 -0700"
	now := time.Now()
	for _, p := range s.Store.Guide("", now.Add(-6*time.Hour), now.Add(14*24*time.Hour)) {
		id, ok := ids[p.ChannelID]
		if !ok {
			continue
		}
		fmt.Fprintf(out, "  <programme start=\"%s\" stop=\"%s\" channel=\"%s\">\n", p.Start.Format(stamp), p.Stop.Format(stamp), text(id))
		element("title", p.Title)
		element("sub-title", p.SubTitle)
		element("desc", p.Description)
		element("category", p.Category)
		if p.Episode != "" {
			element(`episode-num system="onscreen"`, p.Episode)
		}
		fmt.Fprint(out, "  </programme>\n")
	}
	fmt.Fprint(out, "</tv>\n")
}

// started remembers whether anything was sent, so an error can still be answered.
type started struct {
	http.ResponseWriter
	sent bool
}

func (w *started) Write(b []byte) (int, error) {
	if !w.sent {
		w.sent = true
		w.Header().Set("Content-Type", "video/mp2t")
		w.Header().Set("Cache-Control", "no-store")
	}
	n, err := w.ResponseWriter.Write(b)
	if err == nil {
		_ = http.NewResponseController(w.ResponseWriter).Flush()
	}
	return n, err
}

func (s *Server) iptvStream(w http.ResponseWriter, r *http.Request) {
	me, ok := s.keyed(w, r)
	if !ok {
		return
	}
	c, err := s.Store.Channel(strings.TrimSuffix(r.PathValue("file"), ".ts"))
	if err != nil || !s.may(me, c) {
		http.NotFound(w, r)
		return
	}
	if store.IsStation(c.StreamURL) && s.Stations != nil {
		s.Stations.Player.Serve(w, r, c.ID)
		return
	}
	out := &started{ResponseWriter: w}
	err = s.Engine.Stream(r.Context(), c.ID, out)
	if err != nil && r.Context().Err() == nil {
		s.Log.Warn("a player's channel stopped", "channel", c.Name, "err", err.Error())
		if !out.sent {
			code := http.StatusBadGateway
			if errors.Is(err, dvr.ErrNoTuner) {
				code = http.StatusServiceUnavailable
			}
			http.Error(w, "the channel didn't start", code)
		}
	}
}
