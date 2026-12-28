package library

import (
	"context"
	"encoding/json"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

// Break points: programmes made for television fade to black where the commercials went. For
// files without chapters, those moments are found once and remembered by path.

func (l *Library) cutsFile() string { return filepath.Join(l.Dir, "cuts.json") }

// Points are where a break may go in an item: its chapters, else the black moments found.
func (l *Library) Points(x Item) []float64 {
	if len(x.Chapters) > 1 {
		return x.Chapters
	}
	l.mu.RLock()
	defer l.mu.RUnlock()
	return l.cuts[x.Path]
}

// Unchecked returns the local files among items that have no chapters and weren't looked at yet.
func (l *Library) Unchecked(items []Item) []Item {
	l.mu.RLock()
	defer l.mu.RUnlock()
	var out []Item
	for _, x := range items {
		if _, done := l.cuts[x.Path]; !done && len(x.Chapters) < 2 && x.Path != "" && x.Kind != Clip && x.Seconds > 600 {
			out = append(out, x)
		}
	}
	return out
}

// SetCuts remembers break points by file.
func (l *Library) SetCuts(found map[string][]float64) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	for path, points := range found {
		if points == nil {
			points = []float64{} // looked at, none found
		}
		l.cuts[path] = points
	}
	l.version++
	raw, err := json.Marshal(l.cuts)
	if err != nil {
		return err
	}
	return writeFile(l.cutsFile(), raw)
}

var blackRE = regexp.MustCompile(`black_start:([\d.]+) black_end:([\d.]+)`)

// FindCuts looks for black moments, on keyframes only, so an episode takes seconds.
func FindCuts(ctx context.Context, ffmpeg string, x Item) ([]float64, error) {
	args := []string{"-hide_banner", "-nostats", "-nostdin", "-threads", "1", "-skip_frame", "nokey", "-i", x.Path, "-map", "0:V:0",
		"-vf", "scale=160:-2,blackdetect=d=0.05:pix_th=0.12:pic_th=0.95", "-f", "null", "-"}
	out, err := exec.CommandContext(ctx, ffmpeg, args...).CombinedOutput()
	if err != nil {
		return nil, err
	}
	var points []float64
	for _, m := range blackRE.FindAllStringSubmatch(strings.ReplaceAll(string(out), "\r", "\n"), -1) {
		from, _ := strconv.ParseFloat(m[1], 64)
		to, _ := strconv.ParseFloat(m[2], 64)
		if mid := (from + to) / 2; mid > 120 && mid < x.Seconds-120 && to-from <= 15 {
			points = append(points, mid)
		}
	}
	return points, nil
}
