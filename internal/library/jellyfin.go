package library

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
)

type jellyfinItem struct {
	Id, Name, Type, SeriesName, Path, Overview, PremiereDate string
	ParentIndexNumber, IndexNumber, ProductionYear           int
	RunTimeTicks                                             int64
	Tags, Genres                                             []string
	Chapters                                                 []struct{ StartPositionTicks int64 }
}

const ticks = 10_000_000 // per second

// ReadJellyfin lists the videos of a Jellyfin server. get fetches an API path.
func ReadJellyfin(ctx context.Context, userID string, get func(ctx context.Context, path string) ([]byte, error)) ([]Item, error) {
	var out []Item
	for start := 0; ; {
		q := url.Values{"userId": {userID}, "recursive": {"true"}, "includeItemTypes": {"Movie,Episode,Video,MusicVideo"}, "isMissing": {"false"},
			"fields": {"Path,Tags,Genres,Chapters,Overview"}, "enableImages": {"false"}, "enableUserData": {"false"},
			"sortBy": {"DateCreated,SortName"}, "limit": {"500"}, "startIndex": {strconv.Itoa(start)}}
		raw, err := get(ctx, "/Items?"+q.Encode())
		if err != nil {
			return nil, err
		}
		var page struct {
			Items            []jellyfinItem
			TotalRecordCount int
		}
		if err := json.Unmarshal(raw, &page); err != nil {
			return nil, fmt.Errorf("unexpected reply from Jellyfin: %w", err)
		}
		for _, j := range page.Items {
			x := Item{ID: j.Id, Title: j.Name, Kind: Clip, Path: j.Path, Overview: j.Overview, Genres: j.Genres,
				Seconds: float64(j.RunTimeTicks) / ticks, Remote: "/Videos/" + url.PathEscape(j.Id) + "/stream?static=true"}
			switch j.Type {
			case "Movie":
				x.Kind = Movie
			case "Episode":
				x.Kind, x.Show, x.Season, x.Episode = Episode, j.SeriesName, j.ParentIndexNumber, j.IndexNumber
			}
			if len(j.PremiereDate) >= 10 {
				x.Date = j.PremiereDate[:10]
			} else if j.ProductionYear > 0 {
				x.Date = fmt.Sprintf("%04d-01-01", j.ProductionYear)
			}
			// Folder names count as tags too, so a search works the same on both kinds of source.
			x.Tags = append(x.Tags, j.Tags...)
			if dir := strings.Trim(filepath.ToSlash(filepath.Dir(j.Path)), "/."); dir != "" {
				x.Tags = append(x.Tags, strings.Split(dir, "/")...)
			}
			for _, c := range j.Chapters {
				if c.StartPositionTicks > 0 {
					x.Chapters = append(x.Chapters, float64(c.StartPositionTicks)/ticks)
				}
			}
			out = append(out, x)
		}
		start += len(page.Items)
		if len(page.Items) == 0 || start >= page.TotalRecordCount {
			return out, nil
		}
	}
}
