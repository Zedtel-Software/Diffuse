// Package quotes searches what is said in films and shows, using the subtitles a Jellyfin
// server already has.
package quotes

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
)

// Cue is one subtitle line.
type Cue struct {
	Start float64 `json:"s"`
	Text  string  `json:"t"`
}

// Item is a film or episode with its subtitles.
type Item struct {
	ID    string `json:"id"`
	Title string `json:"title"`
	// Show is the series name and episode number, for episodes.
	Show string `json:"show,omitempty"`
	Cues []Cue  `json:"cues"`
	norm []string
}

// Hit is a place something was said.
type Hit struct {
	ItemID string  `json:"itemId"`
	Title  string  `json:"title"`
	Show   string  `json:"show,omitempty"`
	Start  float64 `json:"start"`
	Text   string  `json:"text"`
}

// Index holds the subtitles of a Jellyfin library.
type Index struct {
	URL, Key string
	// Dir caches one file per item, so subtitles are only fetched once.
	Dir    string
	Client *http.Client
	Log    *slog.Logger

	mu    sync.RWMutex
	items map[string]*Item
	busy  bool
}

// Status reports how far indexing has got.
type Status struct {
	Items    int  `json:"items"`
	Indexing bool `json:"indexing"`
}

// Status returns the number of films and episodes that can be searched.
func (x *Index) Status() Status {
	x.mu.RLock()
	defer x.mu.RUnlock()
	return Status{Items: len(x.items), Indexing: x.busy}
}

// Search returns up to limit places where the words of term were said in order.
func (x *Index) Search(term string, limit int) []Hit {
	want := normalize(term)
	hits := []Hit{}
	if len(want) < 3 {
		return hits
	}
	want = " " + want + " "
	x.mu.RLock()
	defer x.mu.RUnlock()
	for _, item := range x.items {
		found := 0
		for i := range item.Cues {
			// A phrase may run into the next line.
			line := " " + item.norm[i] + " "
			both := line
			if i+1 < len(item.Cues) {
				both = line + item.norm[i+1] + " "
			}
			at := strings.Index(both, want)
			if at < 0 || at >= len(line)-1 {
				continue
			}
			text := item.Cues[i].Text
			if at+len(want) > len(line) {
				text += " " + item.Cues[i+1].Text
			}
			hits = append(hits, Hit{ItemID: item.ID, Title: item.Title, Show: item.Show, Start: item.Cues[i].Start, Text: text})
			if len(hits) >= limit {
				return hits
			}
			if found++; found == 3 {
				break
			}
		}
	}
	return hits
}

// Run loads the cache, then keeps up with the library until ctx ends.
func (x *Index) Run(ctx context.Context) {
	x.loadCache()
	for {
		if err := x.Refresh(ctx); err != nil && !errors.Is(err, context.Canceled) {
			x.Log.Warn("quote search: couldn't read the Jellyfin library", "err", err.Error())
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(6 * time.Hour):
		}
	}
}

type stream struct {
	Type                 string
	Index                int
	Language             string
	IsTextSubtitleStream bool
}

type libraryItem struct {
	Id, Name, Type, SeriesName     string
	ParentIndexNumber, IndexNumber int
	MediaSources                   []struct {
		Id           string
		MediaStreams []stream
	}
}

// Refresh fetches the subtitles of anything new, one at a time: Jellyfin reads the whole
// file to extract an embedded track.
func (x *Index) Refresh(ctx context.Context) error {
	x.setBusy(true)
	defer x.setBusy(false)
	seen := map[string]bool{}
	for start := 0; ; {
		body, err := x.get(ctx, "/Items?recursive=true&includeItemTypes=Movie,Episode&fields=MediaSources&sortBy=SortName&limit=200&startIndex="+strconv.Itoa(start))
		if err != nil {
			return err
		}
		var page struct{ Items []libraryItem }
		if err := json.Unmarshal(body, &page); err != nil {
			return fmt.Errorf("unexpected reply from Jellyfin: %w", err)
		}
		if len(page.Items) == 0 {
			break
		}
		start += len(page.Items)
		for _, item := range page.Items {
			seen[item.Id] = true
			if x.has(item.Id) {
				continue
			}
			if err := x.add(ctx, item); err != nil {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				x.Log.Debug("quote search: no subtitles", "item", item.Name, "err", err.Error())
			}
		}
	}
	// Forget what left the library.
	x.mu.Lock()
	defer x.mu.Unlock()
	for id := range x.items {
		if !seen[id] {
			delete(x.items, id)
			_ = os.Remove(x.path(id))
		}
	}
	return nil
}

func (x *Index) add(ctx context.Context, item libraryItem) error {
	source, index := "", -1
	for _, m := range item.MediaSources {
		for _, s := range m.MediaStreams {
			if s.Type != "Subtitle" || !s.IsTextSubtitleStream {
				continue
			}
			english := strings.HasPrefix(strings.ToLower(s.Language), "en")
			if index < 0 || english {
				source, index = m.Id, s.Index
			}
			if english {
				break
			}
		}
		if index >= 0 {
			break
		}
	}
	if index < 0 {
		return nil
	}
	body, err := x.get(ctx, fmt.Sprintf("/Videos/%s/%s/Subtitles/%d/0/Stream.srt", url.PathEscape(item.Id), url.PathEscape(source), index))
	if err != nil {
		return err
	}
	entry := &Item{ID: item.Id, Title: item.Name, Cues: ParseSRT(string(body))}
	if item.Type == "Episode" {
		entry.Show = fmt.Sprintf("%s S%dE%d", item.SeriesName, item.ParentIndexNumber, item.IndexNumber)
	}
	if len(entry.Cues) == 0 {
		return nil
	}
	data, err := json.Marshal(entry)
	if err != nil {
		return err
	}
	if err := os.WriteFile(x.path(item.Id), data, 0o600); err != nil {
		return err
	}
	x.put(entry)
	return nil
}

var markup = regexp.MustCompile(`<[^>]*>|\{[^}]*\}`)

// ParseSRT reads SubRip text.
func ParseSRT(text string) []Cue {
	var cues []Cue
	for _, block := range strings.Split(strings.ReplaceAll(text, "\r", ""), "\n\n") {
		lines := strings.Split(strings.TrimSpace(block), "\n")
		for i, line := range lines {
			from, _, ok := strings.Cut(line, "-->")
			if !ok {
				continue
			}
			var h, m, s, ms int
			if _, err := fmt.Sscanf(strings.TrimSpace(from), "%d:%d:%d,%d", &h, &m, &s, &ms); err != nil {
				break
			}
			said := strings.TrimSpace(markup.ReplaceAllString(strings.Join(lines[i+1:], " "), ""))
			if said != "" {
				cues = append(cues, Cue{Start: float64(h*3600+m*60+s) + float64(ms)/1000, Text: said})
			}
			break
		}
	}
	return cues
}

// normalize keeps letters and digits, lowercased, with single spaces; apostrophes vanish.
func normalize(s string) string {
	var b strings.Builder
	space := false
	for _, r := range strings.ToLower(s) {
		switch {
		case unicode.IsLetter(r) || unicode.IsDigit(r):
			if space && b.Len() > 0 {
				b.WriteByte(' ')
			}
			space = false
			b.WriteRune(r)
		case r == '\'' || r == '’':
		default:
			space = true
		}
	}
	return b.String()
}

func (x *Index) get(ctx context.Context, path string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(x.URL, "/")+path, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", `MediaBrowser Token="`+x.Key+`"`)
	client := x.Client
	if client == nil {
		client = &http.Client{Timeout: 10 * time.Minute}
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("Jellyfin answered %s", resp.Status)
	}
	return io.ReadAll(io.LimitReader(resp.Body, 32<<20))
}

func (x *Index) path(id string) string {
	return filepath.Join(x.Dir, filepath.Base(id)+".json")
}

func (x *Index) has(id string) bool {
	x.mu.RLock()
	defer x.mu.RUnlock()
	return x.items[id] != nil
}

func (x *Index) put(item *Item) {
	item.norm = make([]string, len(item.Cues))
	for i, c := range item.Cues {
		item.norm[i] = normalize(c.Text)
	}
	x.mu.Lock()
	defer x.mu.Unlock()
	if x.items == nil {
		x.items = map[string]*Item{}
	}
	x.items[item.ID] = item
}

func (x *Index) setBusy(busy bool) {
	x.mu.Lock()
	defer x.mu.Unlock()
	x.busy = busy
}

func (x *Index) loadCache() {
	if err := os.MkdirAll(x.Dir, 0o700); err != nil {
		x.Log.Warn("quote search: no cache folder", "err", err.Error())
		return
	}
	files, _ := filepath.Glob(filepath.Join(x.Dir, "*.json"))
	for _, file := range files {
		data, err := os.ReadFile(file)
		if err != nil {
			continue
		}
		var item Item
		if json.Unmarshal(data, &item) == nil && item.ID != "" {
			x.put(&item)
		}
	}
}
