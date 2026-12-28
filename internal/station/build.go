// Package station plays out channels built from the library: it plans what airs when, and
// encodes it as one continuous stream while anyone is watching.
package station

import (
	"crypto/sha1"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/Zedtel-Software/diffuse/internal/library"
	"github.com/Zedtel-Software/diffuse/internal/schedule"
	"github.com/Zedtel-Software/diffuse/internal/store"
)

// Entry kinds.
const (
	Show   = "show"
	Filler = "filler"
	Gap    = "gap" // nothing: a black picture
)

// Entry is a stretch of one file on air.
type Entry struct {
	Start time.Time `json:"start"`
	Stop  time.Time `json:"stop"`
	Kind  string    `json:"kind"`
	Item  string    `json:"item,omitempty"`
	In    float64   `json:"in,omitempty"` // where in the file it starts, in seconds
}

// Programme is one guide entry: its parts, breaks, and the filler until the next one.
type Programme struct {
	Start   time.Time `json:"start"`
	Stop    time.Time `json:"stop"`
	Item    string    `json:"item,omitempty"`
	Entries []Entry   `json:"entries"`
	// Before is the state it was planned from, to plan again from here after a change.
	Before State `json:"before"`
}

// State is where a station is in its rotation and collections.
type State struct {
	Cursors map[string]Cursor `json:"cursors"`
	Rot     int               `json:"rot"`  // index in the rotation
	Done    int               `json:"done"` // items of it aired
	// Slot is the last weekly slot handled.
	Slot time.Time `json:"slot"`
}

// Cursor is the last item aired from a collection, by sort key, so it survives items coming
// and going.
type Cursor struct {
	Last string `json:"last,omitempty"`
	Lap  int    `json:"lap,omitempty"` // shuffles again every lap
}

func (s State) copy() State {
	c := make(map[string]Cursor, len(s.Cursors))
	for k, v := range s.Cursors {
		c[k] = v
	}
	s.Cursors = c
	return s
}

// Timeline is what a station planned.
type Timeline struct {
	Programmes []Programme `json:"programmes"`
	Next       State       `json:"next"`
}

// End is when the plan runs out.
func (t Timeline) End() time.Time {
	if len(t.Programmes) == 0 {
		return time.Time{}
	}
	return t.Programmes[len(t.Programmes)-1].Stop
}

// At is the entry on air at a moment.
func (t Timeline) At(at time.Time) (Entry, bool) {
	i := sort.Search(len(t.Programmes), func(i int) bool { return t.Programmes[i].Stop.After(at) })
	if i == len(t.Programmes) {
		return Entry{}, false
	}
	for _, e := range t.Programmes[i].Entries {
		if e.Stop.After(at) && !e.Start.After(at) {
			return e, true
		}
	}
	return Entry{}, false
}

// ErrNothing means none of a station's searches find anything.
var ErrNothing = errors.New("none of its collections find anything to play")

const (
	minPart     = 180              // seconds of a programme on either side of a break
	longestFill = 30 * time.Minute // more filler than this in a row means a slot should wait instead
	discard     = 30               // clips tried to fill a gap
)

type keyed struct {
	key  string
	item library.Item
}

type collection struct {
	def   store.Collection
	items []library.Item
	keys  map[string]string
	list  []keyed
	lap   int
}

type planner struct {
	station     store.Station
	zone        *time.Location
	points      func(library.Item) []float64
	collections map[string]*collection
	state       State
	before      State // when the programme being planned began
	at          time.Time
	out         []Programme
}

func (p *planner) mark() { p.before = p.state.copy() }

// Validate checks a station's rules (not whether its searches find anything).
func Validate(s store.Station) error {
	if strings.TrimSpace(s.Name) == "" {
		return errors.New("the channel needs a name")
	}
	if strings.TrimSpace(s.Number) == "" {
		return errors.New("the channel needs a number")
	}
	if _, err := zone(s.TimeZone); err != nil {
		return err
	}
	keys := map[string]bool{}
	for _, c := range s.Collections {
		if c.Key == "" || keys[c.Key] {
			return errors.New("every collection needs its own name")
		}
		keys[c.Key] = true
		if _, err := library.Parse(c.Query); err != nil {
			return fmt.Errorf("%s: %w", c.Key, err)
		}
		if c.Order != "chronological" && c.Order != "shuffle" {
			return fmt.Errorf("%s: order must be chronological or shuffle", c.Key)
		}
	}
	uses := func(key string, count int) error {
		if !keys[key] {
			return fmt.Errorf("there is no collection named %q", key)
		}
		if count < 1 || count > 50 {
			return fmt.Errorf("%s: play 1 to 50 at a time", key)
		}
		return nil
	}
	if len(s.Rotation) == 0 && len(s.Slots) == 0 {
		return errors.New("add something to the rotation or a weekly slot")
	}
	for _, p := range s.Rotation {
		if err := uses(p.Collection, p.Count); err != nil {
			return err
		}
	}
	for _, x := range s.Slots {
		if err := uses(x.Collection, x.Count); err != nil {
			return err
		}
		if _, _, err := schedule.ParseClock(x.At); err != nil {
			return err
		}
		if len(x.Weekdays) == 0 {
			return fmt.Errorf("the %s slot needs a weekday", x.At)
		}
		for _, d := range x.Weekdays {
			if d < 0 || d > 6 {
				return errors.New("weekdays are 0 (Sunday) to 6")
			}
		}
	}
	if s.Filler != "" && !keys[s.Filler] {
		return fmt.Errorf("there is no collection named %q", s.Filler)
	}
	if s.Filler == "" && (s.Align != 0 || s.Breaks != nil) {
		return errors.New("breaks and start times need a filler collection")
	}
	if s.Align < 0 || s.Align > 60 || (s.Align > 0 && 60%s.Align != 0) {
		return errors.New("start programmes every 5, 10, 15, 30 or 60 minutes")
	}
	if b := s.Breaks; b != nil && (b.Seconds < 15 || b.Seconds > 900 || b.Every < 1 || b.Every > 240) {
		return errors.New("breaks last 15 to 900 seconds, 1 to 240 minutes apart")
	}
	if w := s.Watermark; w != nil && (w.Image == "" || w.Opacity <= 0 || w.Opacity > 1 || w.Width < 1 || w.Width > 50) {
		return errors.New("the watermark needs an image, an opacity up to 1 and a width of 1 to 50 percent")
	}
	return nil
}

func zone(name string) (*time.Location, error) {
	if name == "" {
		return time.Local, nil
	}
	z, err := time.LoadLocation(name)
	if err != nil {
		return nil, fmt.Errorf("unknown time zone %q", name)
	}
	return z, nil
}

// Extend plans a station from the end of its timeline (or from `now`) until `until`.
func Extend(s store.Station, lib *library.Library, t Timeline, now, until time.Time) (Timeline, error) {
	z, err := zone(s.TimeZone)
	if err != nil {
		return t, err
	}
	p := &planner{station: s, zone: z, points: lib.Points, collections: map[string]*collection{}, state: t.Next.copy(), at: t.End()}
	found := false
	for _, c := range s.Collections {
		items, err := lib.Search(c.Query)
		if err != nil {
			return t, fmt.Errorf("%s: %w", c.Key, err)
		}
		p.collections[c.Key] = &collection{def: c, items: items, keys: library.SortKeys(items), lap: -1}
		found = found || (len(items) > 0 && c.Key != s.Filler)
	}
	if !found {
		return t, ErrNothing
	}
	// Continue the plan; its last programme may still get filler.
	p.out = append(p.out, t.Programmes...)
	if n := len(p.out); n > 0 {
		p.out[n-1].Entries = append([]Entry{}, p.out[n-1].Entries...)
	}
	if p.at.Before(now) {
		p.out = nil
		p.at = now.Truncate(time.Second)
		p.state.Slot = p.at.Add(-time.Second)
	}
	for steps := 0; p.at.Before(until) && steps < 20000; steps++ {
		before := p.at
		if err := p.step(); err != nil {
			return t, err
		}
		if !p.at.After(before) {
			return t, errors.New("the schedule doesn't move forward")
		}
	}
	return Timeline{Programmes: p.out, Next: p.state}, nil
}

// step plans one programme (or one slot).
func (p *planner) step() error {
	p.mark()
	next, due := p.slots()
	if len(due) > 0 {
		played := false
		p.state.Slot = next
		for _, x := range due {
			for n := 0; n < x.Count; n++ {
				if item, ok := p.next(x.Collection, nil, 1); ok {
					p.air(item)
					played = true
				}
			}
		}
		if played {
			return nil
		}
		next, _ = p.slots() // its searches find nothing: carry on with the rotation
	}
	room := time.Duration(1<<62 - 1)
	if !next.IsZero() {
		room = next.Sub(p.at)
	}
	fits := func(x library.Item) bool { return p.length(x) <= room }

	// The rotation's turn, if it fits before the next slot; else anything in it that does.
	for range p.station.Rotation {
		play := p.station.Rotation[p.state.Rot%len(p.station.Rotation)]
		if c := p.collections[play.Collection]; len(c.items) > 0 {
			if item, ok := p.next(play.Collection, fits, 1); ok {
				p.advance(play)
				p.air(item)
				return nil
			}
			break
		}
		p.state.Rot, p.state.Done = (p.state.Rot+1)%len(p.station.Rotation), 0
	}
	for _, play := range p.station.Rotation {
		tries := 1
		if p.collections[play.Collection].def.Order == "shuffle" {
			tries = 200
		}
		if item, ok := p.next(play.Collection, fits, tries); ok {
			p.air(item)
			return nil
		}
	}
	// Nothing fits: filler until the slot, unless that would go on too long.
	if len(p.station.Rotation) == 0 || (p.station.Filler != "" && room <= longestFill) || room < time.Minute {
		p.fill(p.at.Add(room))
		return nil
	}
	for range p.station.Rotation {
		play := p.station.Rotation[p.state.Rot%len(p.station.Rotation)]
		if item, ok := p.next(play.Collection, nil, 1); ok {
			p.advance(play)
			p.air(item)
			return nil
		}
		p.state.Rot, p.state.Done = (p.state.Rot+1)%len(p.station.Rotation), 0
	}
	p.fill(p.at.Add(room))
	return nil
}

func (p *planner) advance(play store.Play) {
	if p.state.Done++; p.state.Done >= play.Count {
		p.state.Rot, p.state.Done = (p.state.Rot+1)%len(p.station.Rotation), 0
	}
}

// slots returns the next slot time not handled yet, and the slots due at it when it has come.
func (p *planner) slots() (time.Time, []store.Slot) {
	var at time.Time
	var which []store.Slot
	for _, x := range p.station.Slots {
		h, m, err := schedule.ParseClock(x.At)
		if err != nil {
			continue
		}
		local := p.state.Slot.In(p.zone)
		for day := 0; day <= 7; day++ {
			t := time.Date(local.Year(), local.Month(), local.Day()+day, h, m, 0, 0, p.zone)
			if !t.After(p.state.Slot) || !containsDay(x.Weekdays, t.Weekday()) {
				continue
			}
			if at.IsZero() || t.Before(at) {
				at, which = t, nil
			}
			if t.Equal(at) {
				which = append(which, x)
			}
			break
		}
	}
	if at.IsZero() || at.After(p.at) {
		return at, nil
	}
	return at, which
}

func containsDay(days []time.Weekday, d time.Weekday) bool {
	for _, x := range days {
		if x == d {
			return true
		}
	}
	return false
}

// next takes the next item of a collection that `ok` accepts, looking at most `tries` ahead.
func (p *planner) next(key string, ok func(library.Item) bool, tries int) (library.Item, bool) {
	c := p.collections[key]
	if c == nil || len(c.items) == 0 {
		return library.Item{}, false
	}
	cur := p.state.Cursors[key]
	for n := 0; n < tries && n < len(c.items); n++ {
		c.order(p.station.ID, cur.Lap)
		i := sort.Search(len(c.list), func(i int) bool { return c.list[i].key > cur.Last })
		if cur == (Cursor{}) && c.def.Start != "" && c.def.Order != "shuffle" {
			i = max(0, slices.IndexFunc(c.list, func(k keyed) bool { return library.IsStart(k.item, c.def.Start) }))
		}
		if i == len(c.list) {
			cur.Lap++
			c.order(p.station.ID, cur.Lap)
			i = 0
		}
		cur.Last = c.list[i].key
		if ok == nil || ok(c.list[i].item) {
			p.state.Cursors[key] = cur
			return c.list[i].item, true
		}
	}
	return library.Item{}, false
}

// order sorts the collection for a lap: always the same chronologically, a new shuffle each lap.
func (c *collection) order(station string, lap int) {
	if c.lap == lap || (c.lap >= 0 && c.def.Order != "shuffle") {
		return
	}
	c.lap = lap
	c.list = c.list[:0]
	for _, x := range c.items {
		key := c.keys[x.ID]
		if c.def.Order == "shuffle" {
			sum := sha1.Sum([]byte(station + c.def.Key + strconv.Itoa(lap) + x.ID))
			key = hex.EncodeToString(sum[:])
		}
		c.list = append(c.list, keyed{key, x})
	}
	sort.Slice(c.list, func(i, j int) bool { return c.list[i].key < c.list[j].key })
}

// cutPoints are where an item's breaks go.
func (p *planner) cutPoints(x library.Item) []float64 {
	b := p.station.Breaks
	if b == nil {
		return nil
	}
	var out []float64
	last := 0.0
	for _, at := range p.points(x) {
		if at >= minPart && x.Seconds-at >= minPart && at-last >= float64(b.Every*60) {
			out = append(out, at)
			last = at
		}
	}
	return out
}

func seconds(s float64) time.Duration {
	return time.Duration(s*1000+0.5) * time.Millisecond
}

// length is the most time an item takes, breaks included.
func (p *planner) length(x library.Item) time.Duration {
	d := seconds(x.Seconds)
	if b := p.station.Breaks; b != nil {
		d += time.Duration(len(p.cutPoints(x))*b.Seconds) * time.Second
	}
	return d
}

func (p *planner) air(x library.Item) {
	defer p.mark()
	p.begin(x.ID)
	from := 0.0
	for _, at := range p.cutPoints(x) {
		p.add(Entry{Kind: Show, Item: x.ID, In: from}, seconds(at-from))
		p.clips(p.at.Add(time.Duration(p.station.Breaks.Seconds) * time.Second))
		from = at
	}
	p.add(Entry{Kind: Show, Item: x.ID, In: from}, seconds(x.Seconds-from))

	next, _ := p.slots()
	limit := func(t time.Time) time.Time {
		if !next.IsZero() && next.After(p.at) && t.After(next) {
			return next
		}
		return t
	}
	switch {
	case p.station.Align > 0:
		local := p.at.In(p.zone)
		step := time.Duration(p.station.Align) * time.Minute
		hour := time.Date(local.Year(), local.Month(), local.Day(), local.Hour(), 0, 0, 0, p.zone)
		into := local.Sub(hour)
		if rest := into % step; rest > 0 {
			p.fill(limit(hour.Add(into - rest + step)))
		}
	case p.station.Breaks != nil && (next.IsZero() || next.After(p.at)):
		p.clips(limit(p.at.Add(time.Duration(p.station.Breaks.Seconds) * time.Second)))
	}
}

func (p *planner) begin(item string) {
	p.out = append(p.out, Programme{Start: p.at, Stop: p.at, Item: item, Before: p.before})
}

func (p *planner) add(e Entry, d time.Duration) {
	if d <= 0 {
		return
	}
	if len(p.out) == 0 {
		p.begin("")
	}
	e.Start, e.Stop = p.at, p.at.Add(d)
	last := &p.out[len(p.out)-1]
	last.Entries = append(last.Entries, e)
	last.Stop = e.Stop
	p.at = e.Stop
}

// clips airs whole filler clips that fit before `until`, and leaves the rest.
func (p *planner) clips(until time.Time) {
	if p.station.Filler == "" {
		return
	}
	for {
		room := until.Sub(p.at)
		x, ok := p.next(p.station.Filler, func(x library.Item) bool { return seconds(x.Seconds) <= room }, discard)
		if !ok {
			return
		}
		p.add(Entry{Kind: Filler, Item: x.ID}, seconds(x.Seconds))
	}
}

// fill airs filler until exactly `until`, ending in a black picture for what's too short for a clip.
func (p *planner) fill(until time.Time) {
	if until.Sub(p.at) > longestFill {
		p.begin("") // long enough for its own guide entry
	}
	p.clips(until)
	p.add(Entry{Kind: Gap}, until.Sub(p.at))
}
