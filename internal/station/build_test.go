package station

import (
	"fmt"
	"log/slog"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/Zedtel-Software/diffuse/internal/library"
	"github.com/Zedtel-Software/diffuse/internal/store"
)

func lib(t *testing.T) *library.Library {
	t.Helper()
	l, err := library.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	var items []library.Item
	for i := 1; i <= 30; i++ {
		items = append(items, library.Item{ID: fmt.Sprintf("a%02d", i), Kind: "episode", Show: "Alpha", Season: 1, Episode: i, Title: fmt.Sprint("A", i),
			Seconds: 1320, Chapters: []float64{60, 400, 500, 900, 1300}, Path: fmt.Sprintf("/a/%d", i)})
		items = append(items, library.Item{ID: fmt.Sprintf("b%02d", i), Kind: "episode", Show: "Beta", Season: 1, Episode: i, Title: fmt.Sprint("B", i),
			Seconds: 2700, Path: fmt.Sprintf("/b/%d", i)})
		items = append(items, library.Item{ID: fmt.Sprintf("c%02d", i), Kind: "clip", Title: fmt.Sprint("Ad ", i), Seconds: 15.5 + float64(i), Tags: []string{"ads"}, Path: fmt.Sprintf("/c/%d", i)})
	}
	if err := l.Replace("s", items); err != nil {
		t.Fatal(err)
	}
	return l
}

func example() store.Station {
	return store.Station{ID: "st", Number: "210", Name: "Test", TimeZone: "America/Toronto",
		Collections: []store.Collection{{Key: "alpha", Query: "show:alpha", Order: "chronological"}, {Key: "beta", Query: "show:beta", Order: "chronological"},
			{Key: "ads", Query: "tag:ads", Order: "shuffle"}},
		Rotation: []store.Play{{Collection: "alpha", Count: 2}, {Collection: "beta", Count: 1}},
		Filler:   "ads"}
}

// check verifies that a plan has no holes or overlaps, and returns the programmes' items.
func check(t *testing.T, tl Timeline, from time.Time) []string {
	t.Helper()
	at := from
	var out []string
	for _, p := range tl.Programmes {
		if !p.Start.Equal(at) {
			t.Fatalf("programme %s starts %s, not %s", p.Item, p.Start, at)
		}
		for _, e := range p.Entries {
			if !e.Start.Equal(at) || !e.Stop.After(e.Start) {
				t.Fatalf("hole or overlap at %s: %+v", at, e)
			}
			at = e.Stop
		}
		if !p.Stop.Equal(at) {
			t.Fatalf("programme %s ends %s, its entries %s", p.Item, p.Stop, at)
		}
		out = append(out, p.Item)
	}
	return out
}

func TestRotationWithBreaks(t *testing.T) {
	s := example()
	s.Breaks = &store.Breaks{Seconds: 120, Every: 5}
	if err := Validate(s); err != nil {
		t.Fatal(err)
	}
	start := time.Date(2026, 12, 28, 1, 0, 0, 0, time.UTC)
	tl, err := Extend(s, lib(t), Timeline{}, start, start.Add(12*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	got := check(t, tl, start)
	if fmt.Sprint(got[:7]) != "[a01 a02 b01 a03 a04 b02 a05]" {
		t.Errorf("order %v", got)
	}
	// Chapters at 400 and 900 qualify: 60 and 1300 are too near the ends, 500 too soon after 400.
	var parts []float64
	var ads time.Duration
	for _, e := range tl.Programmes[0].Entries {
		if e.Kind == Show {
			parts = append(parts, e.In)
		} else if e.Kind == Filler {
			ads += e.Stop.Sub(e.Start)
		}
	}
	if fmt.Sprint(parts) != "[0 400 900]" {
		t.Errorf("parts %v", parts)
	}
	if ads < 3*80*time.Second || ads > 3*120*time.Second {
		t.Errorf("%s of ads in three breaks", ads)
	}
	// Planned in two goes, it's the same plan.
	half, _ := Extend(s, lib(t), Timeline{}, start, start.Add(5*time.Hour))
	whole, err := Extend(s, lib(t), half, start.Add(time.Hour), start.Add(12*time.Hour))
	if err != nil || fmt.Sprint(check(t, whole, start)) != fmt.Sprint(got) {
		t.Errorf("extending differs: %v", err)
	}
	// And planned again from the middle, it carries on with the same programme.
	p := tl.Programmes[4]
	again, _ := Extend(s, lib(t), Timeline{Programmes: tl.Programmes[:4], Next: p.Before}, start, start.Add(12*time.Hour))
	if fmt.Sprint(check(t, again, start)) != fmt.Sprint(got) {
		t.Errorf("replanned %v, was %v", again.Programmes[4].Item, p.Item)
	}
}

func TestSlotsStartOnTime(t *testing.T) {
	s := example()
	s.Collections = append(s.Collections, store.Collection{Key: "late", Query: `show:beta episode:[20 TO 30]`, Order: "chronological"})
	s.Slots = []store.Slot{{Weekdays: []time.Weekday{1, 3}, At: "21:00", Collection: "late", Count: 2}, {Weekdays: []time.Weekday{1}, At: "22:00", Collection: "alpha", Count: 1}}
	s.Align = 30
	if err := Validate(s); err != nil {
		t.Fatal(err)
	}
	z, _ := time.LoadLocation("America/Toronto")
	start := time.Date(2026, 12, 28, 6, 7, 0, 0, z) // a Monday
	tl, err := Extend(s, lib(t), Timeline{}, start, start.Add(72*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	check(t, tl, start)
	aired := map[string]string{}
	for i, p := range tl.Programmes {
		at := p.Start.In(z)
		aired[at.Format("Mon 15:04")] = p.Item
		if i > 0 && at.Minute()%30 != 0 {
			t.Errorf("%s starts at %s", p.Item, at)
		}
	}
	// 45 minutes, padded to the hour; two of them push the 22:00 slot back to 23:00.
	if aired["Mon 21:00"] != "b20" || aired["Mon 22:00"] != "b21" || aired["Mon 23:00"][0] != 'a' || aired["Wed 21:00"] != "b22" {
		t.Errorf("slots: %v %v %v %v", aired["Mon 21:00"], aired["Mon 22:00"], aired["Mon 23:00"], aired["Wed 21:00"])
	}
}

func TestShuffleAirsEverythingBeforeRepeating(t *testing.T) {
	s := example()
	s.Collections[0].Order = "shuffle"
	s.Rotation = []store.Play{{Collection: "alpha", Count: 1}}
	start := time.Date(2026, 12, 28, 0, 0, 0, 0, time.UTC)
	tl, err := Extend(s, lib(t), Timeline{}, start, start.Add(60*22*time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	got := check(t, tl, start)
	seen := map[string]int{}
	for _, x := range got[:30] {
		seen[x]++
	}
	if len(seen) != 30 || fmt.Sprint(got[:30]) == fmt.Sprint(got[30:60]) {
		t.Errorf("%d different in the first lap, or the same order twice", len(seen))
	}
}

func TestNothingToPlay(t *testing.T) {
	s := example()
	s.Collections[0].Query, s.Collections[1].Query = "show:gamma", "show:delta"
	if _, err := Extend(s, lib(t), Timeline{}, time.Now(), time.Now().Add(time.Hour)); err != ErrNothing {
		t.Errorf("err %v", err)
	}
	// One empty collection is skipped.
	s.Collections[1].Query = "show:beta"
	now := time.Now().Truncate(time.Second)
	tl, err := Extend(s, lib(t), Timeline{}, now, now.Add(3*time.Hour))
	if err != nil || check(t, tl, now)[0] != "b01" {
		t.Errorf("%v %+v", err, tl)
	}
}

func TestValidate(t *testing.T) {
	for name, change := range map[string]func(*store.Station){
		"no name":          func(s *store.Station) { s.Name = " " },
		"no number":        func(s *store.Station) { s.Number = "" },
		"bad zone":         func(s *store.Station) { s.TimeZone = "Mars/Base" },
		"bad search":       func(s *store.Station) { s.Collections[0].Query = "(" },
		"twice":            func(s *store.Station) { s.Collections[1].Key = "alpha" },
		"unknown":          func(s *store.Station) { s.Rotation[0].Collection = "zeta" },
		"nothing":          func(s *store.Station) { s.Rotation = nil },
		"align, no filler": func(s *store.Station) { s.Filler, s.Align = "", 30 },
		"odd align":        func(s *store.Station) { s.Align = 7 },
		"bad clock": func(s *store.Station) {
			s.Slots = []store.Slot{{Weekdays: []time.Weekday{1}, At: "25:00", Collection: "alpha", Count: 1}}
		},
		"no weekday": func(s *store.Station) { s.Slots = []store.Slot{{At: "20:00", Collection: "alpha", Count: 1}} },
	} {
		s := example()
		change(&s)
		if Validate(s) == nil {
			t.Errorf("%s was accepted", name)
		}
	}
}

func TestStartsAtAnEpisode(t *testing.T) {
	start := time.Date(2026, 12, 28, 1, 0, 0, 0, time.UTC)
	for from, want := range map[string]string{"S01E29": "[a29 a30 b01 a01 a02 b02]", "alpha s1e29": "[a29 a30 b01 a01 a02 b02]", "A29": "[a29 a30 b01 a01 a02 b02]", "Beta S01E29": "[a01 a02 b01 a03 a04 b02]", "S09E01": "[a01 a02 b01 a03 a04 b02]"} {
		s := example()
		s.Collections[0].Start = from
		tl, err := Extend(s, lib(t), Timeline{}, start, start.Add(8*time.Hour))
		if err != nil {
			t.Fatal(err)
		}
		if got := fmt.Sprint(check(t, tl, start)[:6]); got != want {
			t.Errorf("%s: %s, not %s", from, got, want)
		}
	}
}

func TestChangingTheStart(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "db.json"))
	if err != nil {
		t.Fatal(err)
	}
	log := slog.New(slog.DiscardHandler)
	m := &Manager{Store: st, Library: lib(t), Dir: t.TempDir(), Log: log, Player: &Player{Log: log}}
	now := time.Date(2026, 12, 28, 1, 0, 0, 0, time.UTC)
	m.nowFor = func() time.Time { return now }
	if err := m.Start(); err != nil {
		t.Fatal(err)
	}
	items := func() (out []string) {
		for _, p := range m.plans["st"].Programmes {
			out = append(out, p.Item)
		}
		return out
	}
	s := example()
	save := func(want string) {
		t.Helper()
		saved := s
		saved.Collections = slices.Clone(s.Collections) // the store keeps what it's given
		if err := m.Save(saved, false); err != nil {
			t.Fatal(err)
		}
		if got := fmt.Sprint(items()[:5]); got != want {
			t.Errorf("%s, not %s", got, want)
		}
	}
	save("[a01 a02 b01 a03 a04]")
	s.Collections[0].Start = "S01E20"
	save("[a01 a20 b01 a21 a22]") // what's on stays
	s.Name = "Renamed"
	save("[a01 a20 b01 a21 a22]")   // saving again doesn't start it again
	now = now.Add(30 * time.Minute) // a20 is on
	s.Collections[0].Start = ""
	save("[a01 a20 b01 a21 a22]") // clearing it then keeps the place
}
