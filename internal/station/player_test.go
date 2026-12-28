package station

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/Zedtel-Software/diffuse/internal/library"
	"github.com/Zedtel-Software/diffuse/internal/store"
)

// A channel of short, mismatched files (sizes, rates, one silent, one shorter than its entry, one
// broken) must come out as one stream without holes.
func TestPlayout(t *testing.T) {
	for _, tool := range []string{"ffmpeg", "ffprobe"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skip(tool + " isn't installed")
		}
	}
	dir := t.TempDir()
	make := func(name string, args ...string) string {
		path := filepath.Join(dir, name)
		if out, err := exec.Command("ffmpeg", append(append([]string{"-v", "error"}, args...), path)...).CombinedOutput(); err != nil {
			t.Fatalf("%s: %v %s", name, err, out)
		}
		return path
	}
	files := map[string]string{
		"wide":   make("wide.mkv", "-f", "lavfi", "-i", "testsrc=s=640x272:r=24000/1001:d=6", "-f", "lavfi", "-i", "sine=r=44100:d=6", "-c:v", "libx264", "-c:a", "aac", "-ac", "1"),
		"silent": make("silent.mp4", "-f", "lavfi", "-i", "testsrc2=s=320x240:r=25:d=4", "-c:v", "libx264"),
		"short":  make("short.mp4", "-f", "lavfi", "-i", "testsrc=s=720x480:r=30:d=2", "-f", "lavfi", "-i", "sine=d=2", "-c:v", "libx264", "-c:a", "aac"),
		"long":   make("long.mkv", "-f", "lavfi", "-i", "testsrc=s=320x180:r=30:d=50", "-f", "lavfi", "-i", "sine=d=50", "-c:v", "libx264", "-preset", "ultrafast", "-c:a", "aac"),
		"broken": filepath.Join(dir, "broken.mp4"),
	}
	_ = os.WriteFile(files["broken"], []byte("this is no video"), 0o644)
	mark := make("mark.png", "-f", "lavfi", "-i", "color=red:s=100x50", "-frames:v", "1")

	begin := time.Now()
	var tl Timeline
	at := begin
	for _, x := range []struct {
		item    string
		in, sec float64
	}{{"long", 40, 5}, {"silent", 0, 4}, {"short", 0, 4}, {"broken", 0, 3}, {"", 0, 2}, {"wide", 0, 6}, {"long", 1, 600}} { // the first starts late in its file
		e := Entry{Start: at, Stop: at.Add(seconds(x.sec)), Kind: Show, Item: x.item, In: x.in}
		if x.item == "" {
			e.Kind = Gap
		}
		tl.Programmes = append(tl.Programmes, Programme{Start: e.Start, Stop: e.Stop, Entries: []Entry{e}})
		at = e.Stop
	}
	p := &Player{FFmpeg: "ffmpeg", Encoder: "libx264", Width: 640, Height: 360, Kbps: 800, Log: slog.New(slog.NewTextHandler(io.Discard, nil)), Cache: dir,
		Open: func(x library.Item) (string, string, error) { return files[x.ID], "", nil },
		plan: func(id string, at time.Time) (Entry, library.Item, *store.Watermark, error) {
			e, ok := tl.At(at)
			if !ok {
				t.Error("asked beyond the plan")
			}
			return e, library.Item{ID: e.Item}, &store.Watermark{Image: mark, Opacity: .5, Width: 10}, nil
		}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { p.Serve(w, r, "x") }))
	defer srv.Close()
	defer p.StopAll()

	record := func(name string, seconds int) string {
		path := filepath.Join(dir, name)
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()
		// The way Diffuse records any channel: copied, not encoded again.
		out, err := exec.CommandContext(ctx, "ffmpeg", "-v", "error", "-i", srv.URL, "-t", strconv.Itoa(seconds), "-c", "copy", path).CombinedOutput()
		if err != nil {
			t.Fatalf("%v: %s", err, out)
		}
		if len(out) > 0 {
			t.Logf("ffmpeg said: %s", out)
		}
		return path
	}
	took := time.Now()
	path := record("out.ts", 22)
	if d := time.Since(took); d < 11*time.Second || d > 19*time.Second {
		t.Errorf("22 seconds arrived in %s; it should keep about %s ahead of the clock", d, lead)
	}

	raw, err := exec.Command("ffprobe", "-v", "error", "-of", "json", "-select_streams", "v", "-show_entries", "packet=pts_time,flags", path).Output()
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Packets []struct {
			Pts   string `json:"pts_time"`
			Flags string `json:"flags"`
		} `json:"packets"`
	}
	_ = json.Unmarshal(raw, &doc)
	if len(doc.Packets) < 600 || doc.Packets[0].Flags[0] != 'K' {
		t.Fatalf("%d frames, first %+v", len(doc.Packets), doc.Packets[0])
	}
	worst, last := 0.0, math.NaN()
	for _, x := range doc.Packets {
		pts, _ := strconv.ParseFloat(x.Pts, 64)
		if !math.IsNaN(last) {
			worst = math.Max(worst, math.Abs(pts-last-1.0/frameRate))
		}
		last = pts
	}
	// The broken file costs a moment; everything else must join seamlessly.
	if worst > 1 {
		t.Errorf("a hole of %.2f s", worst)
	}
	holes := 0
	last = math.NaN()
	for _, x := range doc.Packets {
		pts, _ := strconv.ParseFloat(x.Pts, 64)
		if !math.IsNaN(last) && math.Abs(pts-last-1.0/frameRate) > 0.05 {
			holes++
			t.Logf("jump from %.3f to %.3f", last, pts)
		}
		last = pts
	}
	if holes > 1 {
		t.Errorf("%d holes", holes)
	}
	if !p.isSilent("silent") {
		t.Error("the silent file wasn't noticed")
	}

	// A second viewer starts at a keyframe, quickly.
	at2 := time.Now()
	second := record("second.ts", 3)
	if d := time.Since(at2); d > 4*time.Second {
		t.Errorf("a second viewer waited %s", d)
	}
	out, _ := exec.Command("ffprobe", "-v", "error", "-select_streams", "v", "-show_entries", "packet=flags", "-of", "csv=p=0", second).Output()
	if len(out) == 0 || out[0] != 'K' {
		t.Errorf("a second viewer starts with %.10q", out)
	}
}
