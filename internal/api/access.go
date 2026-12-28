package api

import (
	"context"
	"net/http"
	"time"

	"github.com/Zedtel-Software/diffuse/internal/auth"
	"github.com/Zedtel-Software/diffuse/internal/dvr"
	"github.com/Zedtel-Software/diffuse/internal/store"
)

// Who may see what. A channel in a package exists only for accounts that have the package:
// everywhere else it's as if it weren't there, with its guide, live streams and recordings.

type personKey struct{}

// person is who a signed-in request comes from.
func person(r *http.Request) auth.Person {
	p, _ := r.Context().Value(personKey{}).(auth.Person)
	return p
}

func (s *Server) requireAuth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		me, ok := s.Auth.Who(auth.TokenFrom(r))
		if !ok {
			writeError(w, http.StatusUnauthorized, "sign in required")
			return
		}
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), personKey{}, me)))
	})
}

func (s *Server) requireAdmin(next http.Handler) http.Handler {
	return s.requireAuth(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !person(r).Admin {
			writeError(w, http.StatusForbidden, "only an administrator can do this")
			return
		}
		next.ServeHTTP(w, r)
	}))
}

// may reports whether a person has the package a channel is in.
func (s *Server) may(me auth.Person, c store.Channel) bool {
	return me.Admin || me.Account.Has(store.PackageOf(s.Store.Packages(), c))
}

func (s *Server) mayChannel(me auth.Person, id string) bool {
	if me.Admin {
		return true
	}
	c, err := s.Store.Channel(id)
	return err == nil && s.may(me, c)
}

// mayRecording follows the channel. Without one (deleted, or a bare address) only
// administrators see the recording: its package can't be told.
func (s *Server) mayRecording(me auth.Person, r store.Recording) bool {
	return s.mayChannel(me, r.ChannelID)
}

func (s *Server) channelsFor(me auth.Person) []store.Channel {
	all := s.Store.Channels()
	if me.Admin {
		return all
	}
	packages := s.Store.Packages()
	out := []store.Channel{}
	for _, c := range all {
		if me.Account.Has(store.PackageOf(packages, c)) {
			c.StreamURL = "" // often holds the subscription's sign-in; the apps watch through /live
			out = append(out, c)
		}
	}
	return out
}

func (s *Server) guideFor(me auth.Person, channel string, from, to time.Time) []store.Programme {
	all := s.Store.Guide(channel, from, to)
	if me.Admin {
		return all
	}
	allowed := map[string]bool{}
	for _, c := range s.channelsFor(me) {
		allowed[c.ID] = true
	}
	out := []store.Programme{}
	for _, p := range all {
		if allowed[p.ChannelID] {
			out = append(out, p)
		}
	}
	return out
}

func (s *Server) recordingsFor(me auth.Person, statuses ...store.Status) []recordingView {
	out := []recordingView{}
	for _, x := range s.Store.Recordings(statuses...) {
		if s.mayRecording(me, x) {
			out = append(out, viewFor(me, x))
		}
	}
	return out
}

func viewFor(me auth.Person, r store.Recording) recordingView {
	if !me.Admin {
		r.StreamURL = ""
	}
	return view(r)
}

// recordingFor finds the request's recording. change: only its owner and administrators.
func (s *Server) recordingFor(w http.ResponseWriter, r *http.Request, change bool) (store.Recording, bool) {
	me := person(r)
	rec, err := s.Store.Recording(r.PathValue("id"))
	if err != nil || !s.mayRecording(me, rec) {
		writeError(w, http.StatusNotFound, "not found")
		return rec, false
	}
	if change && !me.Admin && rec.Account != me.Account.ID {
		writeError(w, http.StatusForbidden, "this is someone else's recording")
		return rec, false
	}
	return rec, true
}

func (s *Server) ownSeries(w http.ResponseWriter, r *http.Request) bool {
	me := person(r)
	x, err := s.Store.GetSeries(r.PathValue("id"))
	if err != nil || !s.mayChannel(me, x.ChannelID) {
		writeError(w, http.StatusNotFound, "not found")
		return false
	}
	if !me.Admin && x.Account != me.Account.ID {
		writeError(w, http.StatusForbidden, "this is someone else's series")
		return false
	}
	return true
}

// mayRecord checks a new recording or series: accounts record channels they have, not addresses.
func (s *Server) mayRecord(w http.ResponseWriter, me auth.Person, channel, streamURL, programme string) bool {
	if me.Admin {
		return true
	}
	if streamURL != "" {
		writeError(w, http.StatusForbidden, "only an administrator can record an address; choose a channel")
		return false
	}
	if programme != "" {
		p, err := s.Store.Programme(programme)
		if err != nil || !s.mayChannel(me, p.ChannelID) {
			writeError(w, http.StatusNotFound, "not found")
			return false
		}
		if channel == "" {
			return true
		}
	}
	if !s.mayChannel(me, channel) {
		writeError(w, http.StatusNotFound, "not found")
		return false
	}
	return true
}

func (s *Server) liveFor(me auth.Person) []dvr.LiveSession {
	var out []dvr.LiveSession
	for _, x := range s.Engine.LiveSessions() {
		if s.mayChannel(me, x.ChannelID) {
			out = append(out, x)
		}
	}
	return out
}

// liveSession is the request's live session; losing the package ends it for that person.
func (s *Server) liveSession(r *http.Request, viewer string) (dvr.LiveSession, error) {
	x, err := s.Engine.LiveSessionInfo(r.PathValue("id"), "")
	if err != nil {
		return x, err
	}
	if !s.mayChannel(person(r), x.ChannelID) {
		return dvr.LiveSession{}, store.ErrNotFound
	}
	if viewer == "" {
		return x, nil
	}
	return s.Engine.LiveSessionInfo(x.ID, viewer)
}

// DeviceAllowed is for notifications: a device hears about recordings its owner may see.
func (s *Server) DeviceAllowed(d store.Device, r store.Recording) bool {
	if d.Account == "" {
		return true
	}
	a, err := s.Store.Account(d.Account)
	return err == nil && !a.Disabled && s.mayRecording(auth.Person{Account: a, Admin: a.Admin}, r)
}
