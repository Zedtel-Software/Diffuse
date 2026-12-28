package station

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"github.com/Zedtel-Software/diffuse/internal/library"
	"github.com/Zedtel-Software/diffuse/internal/store"
)

const (
	planAhead = 72 * time.Hour // how far the guide goes
	planAgain = 48 * time.Hour // when less than this is left, plan more
	keepPast  = 6 * time.Hour
)

// Manager keeps every station's plan going and its guide current.
type Manager struct {
	Store   *store.Store
	Library *library.Library
	Player  *Player
	Dir     string // plans, one JSON file per station
	FFmpeg  string
	Log     *slog.Logger

	mu     sync.Mutex
	plans  map[string]*plan
	wake   chan struct{}
	nowFor func() time.Time // tests
}

type plan struct {
	Timeline
	err string
}

func (m *Manager) now() time.Time {
	if m.nowFor != nil {
		return m.nowFor()
	}
	return time.Now()
}

// Start loads the plans. Call Run to keep them going.
func (m *Manager) Start() error {
	if err := os.MkdirAll(m.Dir, 0o755); err != nil {
		return err
	}
	m.plans = map[string]*plan{}
	m.wake = make(chan struct{}, 1)
	for _, s := range m.Store.Stations() {
		p := &plan{}
		if raw, err := os.ReadFile(m.file(s.ID)); err == nil {
			_ = json.Unmarshal(raw, &p.Timeline) // unreadable: planned from scratch
		}
		m.plans[s.ID] = p
	}
	m.Player.plan = m.entryAt
	return nil
}

// Run plans ahead until ctx ends.
func (m *Manager) Run(ctx context.Context) {
	t := time.NewTicker(time.Minute)
	defer t.Stop()
	go m.findCuts(ctx)
	for {
		m.PlanAll()
		select {
		case <-ctx.Done():
			m.Player.StopAll()
			return
		case <-t.C:
		case <-m.wake:
		}
	}
}

// Wake plans now instead of within the minute (the library changed).
func (m *Manager) Wake() {
	select {
	case m.wake <- struct{}{}:
	default:
	}
}

func (m *Manager) file(id string) string { return filepath.Join(m.Dir, filepath.Base(id)+".json") }

// PlanAll extends the plans that are running out.
func (m *Manager) PlanAll() {
	m.mu.Lock()
	defer m.mu.Unlock()
	guides := map[string][]store.Programme{}
	for _, s := range m.Store.Stations() {
		if m.extendLocked(s) {
			guides[s.ID] = m.guideLocked(s)
		}
	}
	m.saveGuide(guides)
}

func (m *Manager) saveGuide(guides map[string][]store.Programme) {
	if len(guides) == 0 {
		return
	}
	if err := m.Store.ReplaceGuide(guides, m.now().Add(-keepPast)); err != nil {
		m.Log.Error("couldn't save the guide of built channels", "err", err.Error())
	}
}

// extendLocked plans more when needed and reports whether the plan changed.
func (m *Manager) extendLocked(s store.Station) bool {
	p := m.plans[s.ID]
	if p == nil {
		p = &plan{}
		m.plans[s.ID] = p
	}
	now := m.now()
	if p.End().Sub(now) > planAgain {
		return false
	}
	for len(p.Programmes) > 1 && p.Programmes[0].Stop.Before(now.Add(-keepPast)) {
		p.Programmes = p.Programmes[1:]
	}
	next, err := Extend(s, m.Library, p.Timeline, now, now.Add(planAhead))
	if err != nil {
		if p.err != err.Error() {
			m.Log.Warn("can't plan a built channel", "channel", s.Name, "err", err.Error())
		}
		p.err = err.Error()
		return false
	}
	p.Timeline, p.err = next, ""
	raw, err := json.Marshal(p.Timeline)
	if err == nil {
		err = os.WriteFile(m.file(s.ID)+".tmp", raw, 0o600)
	}
	if err == nil {
		err = os.Rename(m.file(s.ID)+".tmp", m.file(s.ID))
	}
	if err != nil {
		m.Log.Error("couldn't save a channel's plan", "channel", s.Name, "err", err.Error())
	}
	return true
}

func (m *Manager) guideLocked(s store.Station) []store.Programme {
	var out []store.Programme
	for _, p := range m.plans[s.ID].Programmes {
		g := store.Programme{ID: fmt.Sprintf("%s-%d", s.ID, p.Start.Unix()), ChannelID: s.ID, Title: s.Name, Start: p.Start.UTC(), Stop: p.Stop.UTC()}
		if x, ok := m.Library.Item(p.Item); ok {
			g.Title, g.Description = x.Title, x.Overview
			if x.Kind == library.Episode && x.Show != "" {
				g.Title, g.SubTitle = x.Show, x.Title
				g.Episode = fmt.Sprintf("S%02dE%02d", x.Season, x.Episode)
			}
			if x.Kind == library.Movie {
				g.Category = "Movie"
			} else if len(x.Genres) > 0 {
				g.Category = x.Genres[0]
			}
		}
		out = append(out, g)
	}
	return out
}

// Save checks and stores a station, and plans it again from the end of what's on now.
// reset starts it over instead.
func (m *Manager) Save(s store.Station, reset bool) error {
	if err := Validate(s); err != nil {
		return err
	}
	old, _ := m.Store.Station(s.ID)
	if err := m.Store.PutStation(s); err != nil {
		return err
	}
	// A new starting point applies now, not only the first time.
	var restart []string
	for _, c := range s.Collections {
		if c.Start != "" && !slices.ContainsFunc(old.Collections, func(o store.Collection) bool { return o.Key == c.Key && o.Start == c.Start }) {
			restart = append(restart, c.Key)
		}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.replanLocked(s, reset, restart...)
	return nil
}

func (m *Manager) replanLocked(s store.Station, reset bool, restart ...string) {
	p := m.plans[s.ID]
	if p == nil || reset {
		p = &plan{}
		m.plans[s.ID] = p
	}
	now := m.now()
	for i, x := range p.Programmes {
		if x.Start.After(now) {
			p.Timeline = Timeline{Programmes: p.Programmes[:i:i], Next: x.Before.copy()}
			break
		}
	}
	if len(restart) > 0 {
		p.Next = p.Next.copy()
		for _, key := range restart {
			delete(p.Next.Cursors, key)
		}
	}
	// What's on may be the last one planned, with state for what follows it: nothing to undo.
	m.extendLocked(s)
	m.saveGuide(map[string][]store.Programme{s.ID: m.guideLocked(s)})
}

// Delete removes a station, its plan and its channel.
func (m *Manager) Delete(id string) error {
	if err := m.Store.DeleteStation(id); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.plans, id)
	_ = os.Remove(m.file(id))
	m.Player.Stop(id)
	return nil
}

// Status is a station's plan, for the admin.
type Status struct {
	Error string    `json:"error,omitempty"`
	Until time.Time `json:"until,omitzero"`
	OnAir bool      `json:"onAir"` // someone is watching, so it's being encoded
	Now   string    `json:"now,omitempty"`
}

func (m *Manager) Status(id string) Status {
	m.mu.Lock()
	defer m.mu.Unlock()
	st := Status{OnAir: m.Player.Running(id)}
	p := m.plans[id]
	if p == nil {
		return st
	}
	st.Error, st.Until = p.err, p.End()
	now := m.now()
	for _, x := range p.Programmes {
		if !x.Start.After(now) && x.Stop.After(now) {
			if item, ok := m.Library.Item(x.Item); ok {
				st.Now = item.Title
				if item.Show != "" {
					st.Now = item.Show + ": " + item.Title
				}
			}
		}
	}
	return st
}

// entryAt is what the player asks for: what's on at a moment, and how to draw it.
func (m *Manager) entryAt(id string, at time.Time) (Entry, library.Item, *store.Watermark, error) {
	s, err := m.Store.Station(id)
	if err != nil {
		return Entry{}, library.Item{}, nil, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	p := m.plans[id]
	if p == nil {
		return Entry{}, library.Item{}, nil, errors.New("it has no plan yet")
	}
	e, ok := p.At(at)
	if !ok {
		if p.err != "" {
			return Entry{}, library.Item{}, nil, errors.New(p.err)
		}
		return Entry{Start: at, Stop: at.Add(10 * time.Second), Kind: Gap}, library.Item{}, nil, nil
	}
	x, ok := m.Library.Item(e.Item)
	if !ok {
		e.Kind = Gap // it left the library since
	}
	if e.Kind != Show {
		return e, x, nil, nil
	}
	return e, x, s.Watermark, nil
}

// findCuts looks for break points in programmes that have no chapters, on channels with breaks,
// one file at a time in the background. They're used the next time the programme is planned.
func (m *Manager) findCuts(ctx context.Context) {
	for {
		found := map[string][]float64{}
		for _, s := range m.Store.Stations() {
			if s.Breaks == nil {
				continue
			}
			for _, c := range s.Collections {
				if c.Key == s.Filler {
					continue
				}
				items, _ := m.Library.Search(c.Query)
				for _, x := range m.Library.Unchecked(items) {
					if _, done := found[x.Path]; done {
						continue
					}
					if _, err := os.Stat(x.Path); err != nil {
						continue // only Jellyfin can open it
					}
					points, err := library.FindCuts(ctx, m.FFmpeg, x)
					if ctx.Err() != nil {
						return
					}
					if err != nil {
						points = nil
					}
					found[x.Path] = points
					if len(found) >= 20 {
						_ = m.Library.SetCuts(found)
						found = map[string][]float64{}
					}
				}
			}
		}
		if len(found) > 0 {
			_ = m.Library.SetCuts(found)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(10 * time.Minute):
		}
	}
}
