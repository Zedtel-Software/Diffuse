// Package library indexes the videos built channels play: folders on this server and
// Jellyfin libraries.
package library

import (
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
)

// Item kinds.
const (
	Movie   = "movie"
	Episode = "episode"
	Clip    = "clip" // commercials, trailers, web video
)

// Item is one video.
type Item struct {
	ID      string  `json:"id"`
	Source  string  `json:"source"` // provider id
	Kind    string  `json:"kind"`
	Title   string  `json:"title"`
	Show    string  `json:"show,omitempty"`
	Season  int     `json:"season,omitempty"`
	Episode int     `json:"episode,omitempty"`
	Date    string  `json:"date,omitempty"` // first aired or released, YYYY-MM-DD
	Seconds float64 `json:"seconds"`
	// Tags are Jellyfin's, or the names of the folders a file is in.
	Tags     []string `json:"tags,omitempty"`
	Genres   []string `json:"genres,omitempty"`
	Overview string   `json:"overview,omitempty"`
	// Path is the file. When it can't be opened here, Remote is where Jellyfin serves it.
	Path   string `json:"path,omitempty"`
	Remote string `json:"remote,omitempty"`
	// Chapters are the points a break may go, in seconds.
	Chapters []float64 `json:"chapters,omitempty"`
	Silent   bool      `json:"silent,omitempty"` // no audio track
	// Stamp changes when the file does.
	Stamp string `json:"stamp,omitempty"`

	words fields
}

// fields are an item's texts, normalised for searching.
type fields struct {
	title, show string
	tags        []string
	genres      []string
}

// Minutes is the length in whole minutes, rounded.
func (i Item) Minutes() int { return int(i.Seconds/60 + 0.5) }

// Library holds the items of every source.
type Library struct {
	Dir string // one JSON file per source

	mu      sync.RWMutex
	sources map[string][]Item
	byID    map[string]*Item
	cuts    map[string][]float64 // file → break points found in it (cuts.go)
	version int
}

// Open loads what was indexed before.
func Open(dir string) (*Library, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	l := &Library{Dir: dir, sources: map[string][]Item{}, byID: map[string]*Item{}, cuts: map[string][]float64{}}
	files, _ := filepath.Glob(filepath.Join(dir, "source-*.json"))
	for _, f := range files {
		raw, err := os.ReadFile(f)
		if err != nil {
			return nil, err
		}
		var items []Item
		if json.Unmarshal(raw, &items) != nil {
			continue // it is rebuilt on the next refresh
		}
		id := strings.TrimSuffix(strings.TrimPrefix(filepath.Base(f), "source-"), ".json")
		l.set(id, items)
	}
	if raw, err := os.ReadFile(l.cutsFile()); err == nil {
		_ = json.Unmarshal(raw, &l.cuts)
	}
	return l, nil
}

func (l *Library) set(source string, items []Item) {
	for i := range items {
		x := &items[i]
		x.Source = source
		x.words = fields{title: Normalize(x.Title), show: Normalize(x.Show)}
		for _, t := range x.Tags {
			x.words.tags = append(x.words.tags, Normalize(t))
		}
		for _, g := range x.Genres {
			x.words.genres = append(x.words.genres, Normalize(g))
		}
	}
	l.sources[source] = items
	l.byID = map[string]*Item{}
	for _, list := range l.sources {
		for i := range list {
			l.byID[list[i].ID] = &list[i]
		}
	}
	l.version++
}

// Replace swaps a source's items.
func (l *Library) Replace(source string, items []Item) error {
	raw, err := json.Marshal(items)
	if err != nil {
		return err
	}
	if err := writeFile(l.sourceFile(source), raw); err != nil {
		return err
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.set(source, items)
	return nil
}

// Remove forgets a source.
func (l *Library) Remove(source string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if _, ok := l.sources[source]; ok {
		l.set(source, nil)
		delete(l.sources, source)
	}
	_ = os.Remove(l.sourceFile(source))
}

func (l *Library) sourceFile(source string) string {
	return filepath.Join(l.Dir, "source-"+filepath.Base(source)+".json")
}

func writeFile(path string, raw []byte) error {
	if err := os.WriteFile(path+".tmp", raw, 0o600); err != nil {
		return err
	}
	return os.Rename(path+".tmp", path)
}

// Items returns a source's items, for an incremental scan.
func (l *Library) Items(source string) []Item {
	l.mu.RLock()
	defer l.mu.RUnlock()
	return append([]Item(nil), l.sources[source]...)
}

// Item returns one item by id.
func (l *Library) Item(id string) (Item, bool) {
	l.mu.RLock()
	defer l.mu.RUnlock()
	x, ok := l.byID[id]
	if !ok {
		return Item{}, false
	}
	return *x, true
}

// Version changes whenever the items do.
func (l *Library) Version() int {
	l.mu.RLock()
	defer l.mu.RUnlock()
	return l.version
}

// Search returns the items a query matches, in chronological order. The same file in two
// sources (a folder and Jellyfin) counts once, as Jellyfin's, which knows more about it.
func (l *Library) Search(query string) ([]Item, error) {
	match, err := Parse(query)
	if err != nil {
		return nil, err
	}
	l.mu.RLock()
	defer l.mu.RUnlock()
	paths := map[string]int{}
	out := []Item{}
	for _, list := range l.sources {
		for i := range list {
			x := &list[i]
			if x.Seconds <= 0 || !match(x) {
				continue
			}
			if x.Path != "" {
				if at, dup := paths[x.Path]; dup {
					if x.Remote != "" {
						out[at] = *x
					}
					continue
				}
				paths[x.Path] = len(out)
			}
			out = append(out, *x)
		}
	}
	keys := SortKeys(out)
	sort.Slice(out, func(i, j int) bool { return keys[out[i].ID] < keys[out[j].ID] })
	return out, nil
}

// SortKeys orders items chronologically: one show by season and episode (specials last), a mix by
// date, with undated items after the dated ones.
func SortKeys(items []Item) map[string]string {
	oneShow := len(items) > 0 && items[0].Show != ""
	for _, x := range items {
		if x.Show != items[0].Show {
			oneShow = false
			break
		}
	}
	keys := make(map[string]string, len(items))
	for _, x := range items {
		season := x.Season
		if season == 0 {
			season = 9999
		}
		number := pad(season) + pad(x.Episode)
		date := x.Date
		if date == "" {
			date = "9999-99-99"
		}
		if oneShow {
			date = ""
		}
		keys[x.ID] = date + "|" + x.words.show + "|" + number + "|" + x.words.title + "|" + x.ID
	}
	return keys
}

func pad(n int) string {
	s := "00000"
	d := []byte(s)
	for i := len(d) - 1; i >= 0 && n > 0; i-- {
		d[i] = byte('0' + n%10)
		n /= 10
	}
	return string(d)
}

var startNumber = regexp.MustCompile(`(?i)^(.*?)\s*\bs(\d{1,4})\s*e(\d{1,4})$`)

// IsStart reports whether an item is the one a starting point names: "S15E04", with or without
// the show before it, or a title.
func IsStart(x Item, start string) bool {
	if m := startNumber.FindStringSubmatch(strings.TrimSpace(start)); m != nil {
		season, _ := strconv.Atoi(m[2])
		episode, _ := strconv.Atoi(m[3])
		show := Normalize(m[1])
		return x.Season == season && x.Episode == episode && (show == "" || show == Normalize(x.Show))
	}
	name := Normalize(start)
	return name != "" && (name == Normalize(x.Title) || name == Normalize(x.Show+" "+x.Title))
}

// FindStart returns the item a starting point names, the first of them in airing order.
func FindStart(items []Item, start string) (Item, bool) {
	keys := SortKeys(items)
	var best Item
	found := false
	for _, x := range items {
		if IsStart(x, start) && (!found || keys[x.ID] < keys[best.ID]) {
			best, found = x, true
		}
	}
	return best, found
}
