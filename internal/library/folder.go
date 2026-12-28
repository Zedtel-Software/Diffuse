package library

import (
	"context"
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

var videoTypes = map[string]bool{".mkv": true, ".mp4": true, ".m4v": true, ".avi": true, ".mov": true, ".ts": true, ".m2ts": true,
	".mpg": true, ".mpeg": true, ".webm": true, ".wmv": true, ".flv": true, ".ogv": true, ".divx": true}

var (
	episodeRE = regexp.MustCompile(`(?i)\bS(\d{1,4})[ ._-]*E(\d{1,4})\b`)
	crossRE   = regexp.MustCompile(`(?i)\b(\d{1,2})x(\d{2,3})\b`)
	seasonRE  = regexp.MustCompile(`(?i)^(season|series|saison)[ ._-]*\d+|^specials$|^s\d{1,2}$`)
	yearRE    = regexp.MustCompile(`[\[(]((?:19|20)\d{2})[\])]`)
	bracketRE = regexp.MustCompile(`\[[^\]]*\]|\((?:19|20)\d{2}\)`)
)

// ScanFolder indexes the videos under root. Files that didn't change since `known` aren't read
// again. Files that can't be read are left out.
func ScanFolder(ctx context.Context, ffprobe, root string, known []Item) ([]Item, error) {
	if info, err := os.Stat(root); err != nil {
		return nil, fmt.Errorf("can't open the folder: %w", err)
	} else if !info.IsDir() {
		return nil, fmt.Errorf("%s isn't a folder", root)
	}
	have := map[string]Item{}
	for _, x := range known {
		have[x.Path] = x
	}
	var items []Item
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil {
			if path == root {
				return err
			}
			return nil // an unreadable subfolder doesn't stop the rest
		}
		if strings.HasPrefix(d.Name(), ".") && path != root {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if d.IsDir() || !videoTypes[strings.ToLower(filepath.Ext(path))] {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return nil
		}
		x := Describe(root, path)
		x.Stamp = fmt.Sprintf("%d-%d", info.Size(), info.ModTime().Unix())
		if old, ok := have[path]; ok && old.Stamp == x.Stamp {
			x.Seconds, x.Chapters, x.Silent = old.Seconds, old.Chapters, old.Silent
		}
		items = append(items, x)
		return nil
	})
	if err != nil {
		return nil, err
	}
	// Read the new ones, a few at a time.
	var wg sync.WaitGroup
	slots := make(chan struct{}, 4)
	for i := range items {
		if items[i].Seconds > 0 {
			continue
		}
		slots <- struct{}{}
		if ctx.Err() != nil {
			break
		}
		wg.Add(1)
		go func(x *Item) {
			defer func() { <-slots; wg.Done() }()
			if m, err := Probe(ctx, ffprobe, x.Path, ""); err == nil {
				x.Seconds, x.Chapters, x.Silent = m.Seconds, m.Chapters, !m.Audio
			}
		}(&items[i])
	}
	wg.Wait()
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	out := items[:0]
	for _, x := range items {
		if x.Seconds > 0 {
			out = append(out, x)
		}
	}
	return out, nil
}

// Describe reads what a file is from its name and folders.
func Describe(root, path string) Item {
	sum := sha1.Sum([]byte(path))
	x := Item{ID: hex.EncodeToString(sum[:10]), Path: path, Kind: Clip}
	name := strings.TrimSuffix(filepath.Base(path), filepath.Ext(path))
	rel, _ := filepath.Rel(root, filepath.Dir(path))
	var folders []string
	if rel != "." && rel != "" {
		folders = strings.Split(filepath.ToSlash(rel), "/")
	}
	x.Tags = append([]string{filepath.Base(root)}, folders...)

	m := episodeRE.FindStringSubmatchIndex(name)
	if m == nil {
		m = crossRE.FindStringSubmatchIndex(name)
	}
	if m != nil {
		x.Kind = Episode
		x.Season, _ = strconv.Atoi(name[m[2]:m[3]])
		x.Episode, _ = strconv.Atoi(name[m[4]:m[5]])
		for i := len(folders) - 1; i >= 0; i-- {
			if !seasonRE.MatchString(folders[i]) {
				x.Show = clean(folders[i])
				break
			}
		}
		if x.Show == "" {
			x.Show = clean(name[:m[0]])
		}
		if x.Title = clean(name[m[1]:]); x.Title == "" {
			x.Title = fmt.Sprintf("Episode %d", x.Episode)
		}
		return x
	}
	x.Title = clean(name)
	if y := yearRE.FindStringSubmatch(name); y != nil {
		x.Kind = Movie
		x.Date = y[1] + "-01-01"
	}
	return x
}

func clean(s string) string {
	s = bracketRE.ReplaceAllString(s, " ")
	if !strings.Contains(strings.TrimSpace(s), " ") {
		s = strings.NewReplacer(".", " ", "_", " ").Replace(s)
	}
	return strings.Trim(strings.Join(strings.Fields(s), " "), " -_.")
}

// Media is what ffprobe says about a file or stream.
type Media struct {
	Seconds  float64
	Audio    bool
	Video    bool
	Chapters []float64
}

// Probe reads a file or address. headers are sent with http requests ("Name: value\r\n").
func Probe(ctx context.Context, ffprobe, input, headers string) (Media, error) {
	ctx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	args := []string{"-v", "error", "-of", "json", "-show_entries", "format=duration:stream=codec_type:stream_disposition=attached_pic:chapter=start_time", "-show_chapters"}
	if headers != "" {
		args = append(args, "-headers", headers)
	}
	raw, err := exec.CommandContext(ctx, ffprobe, append(args, "-i", input)...).Output()
	if err != nil {
		return Media{}, fmt.Errorf("ffprobe: %w", err)
	}
	var doc struct {
		Format struct {
			Duration string `json:"duration"`
		} `json:"format"`
		Streams []struct {
			Type        string `json:"codec_type"`
			Disposition struct {
				Picture int `json:"attached_pic"`
			} `json:"disposition"`
		} `json:"streams"`
		Chapters []struct {
			Start string `json:"start_time"`
		} `json:"chapters"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return Media{}, err
	}
	var m Media
	m.Seconds, _ = strconv.ParseFloat(doc.Format.Duration, 64)
	for _, s := range doc.Streams {
		m.Audio = m.Audio || s.Type == "audio"
		m.Video = m.Video || (s.Type == "video" && s.Disposition.Picture == 0)
	}
	for _, c := range doc.Chapters {
		if at, err := strconv.ParseFloat(c.Start, 64); err == nil && at > 0 {
			m.Chapters = append(m.Chapters, at)
		}
	}
	if !m.Video {
		return m, fmt.Errorf("there is no video in it")
	}
	return m, nil
}
