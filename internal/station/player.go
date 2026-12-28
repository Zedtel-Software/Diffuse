package station

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Zedtel-Software/diffuse/internal/library"
	"github.com/Zedtel-Software/diffuse/internal/store"
)

// Player encodes stations while someone is watching. Every file becomes the same kind of
// video, with timestamps that carry on from the one before, so players see one endless stream.
type Player struct {
	FFmpeg  string
	Encoder string // "libx264", "h264_nvenc", "h264_vaapi", "h264_qsv", "h264_videotoolbox"
	Device  string // for h264_vaapi
	Width   int
	Height  int
	Kbps    int
	Log     *slog.Logger
	// Open says how ffmpeg reads an item: its file, or an address and request headers.
	Open func(library.Item) (input, headers string, err error)
	// Cache keeps downloaded watermarks.
	Cache string

	plan func(id string, at time.Time) (Entry, library.Item, *store.Watermark, error)

	mu     sync.Mutex
	hubs   map[string]*hub
	silent map[string]bool // items found to have no audio

	paceOnce sync.Once
	paces    bool
}

const (
	lead      = 8 * time.Second  // how far ahead of the clock the stream is encoded
	idle      = 20 * time.Second // how long it goes on without viewers
	frameRate = 30
	gopSec    = 2
	clockBase = 10 * time.Second // timestamps start here, away from zero
)

// PickEncoder returns the encoder to use: what was asked for, or for "auto" the graphics
// card's when it works.
func PickEncoder(ffmpeg, want string) string {
	if want != "" && want != "auto" {
		return want
	}
	for _, e := range []string{"h264_nvenc", "h264_videotoolbox"} {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		err := exec.CommandContext(ctx, ffmpeg, "-v", "error", "-nostdin", "-f", "lavfi", "-i", "color=black:s=640x360:r=30", "-frames:v", "5",
			"-pix_fmt", "yuv420p", "-c:v", e, "-f", "null", "-").Run()
		cancel()
		if err == nil {
			return e
		}
	}
	return "libx264"
}

// ffmpegPaces reports whether ffmpeg can start with a burst and then keep to the clock by itself
// (6.1 and later). With an older one, encode holds it back.
func (p *Player) ffmpegPaces() bool {
	p.paceOnce.Do(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		out, _ := exec.CommandContext(ctx, p.FFmpeg, "-hide_banner", "-h", "full").Output()
		p.paces = bytes.Contains(out, []byte("-readrate_initial_burst"))
	})
	return p.paces
}

// Running reports whether a station is being encoded.
func (p *Player) Running(id string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.hubs[id] != nil
}

// Stop ends a station's stream for everyone.
func (p *Player) Stop(id string) {
	p.mu.Lock()
	h := p.hubs[id]
	p.mu.Unlock()
	if h != nil {
		h.cancel()
	}
}

// StopAll ends every stream.
func (p *Player) StopAll() {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, h := range p.hubs {
		h.cancel()
	}
}

// Serve streams a station as MPEG-TS until the viewer leaves.
func (p *Player) Serve(w http.ResponseWriter, r *http.Request, id string) {
	if _, _, _, err := p.plan(id, time.Now()); err != nil {
		code := http.StatusServiceUnavailable
		if errors.Is(err, store.ErrNotFound) {
			code = http.StatusNotFound
		}
		http.Error(w, err.Error(), code)
		return
	}
	data, leave := p.join(id)
	defer leave()
	w.Header().Set("Content-Type", "video/mp2t")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	rc := http.NewResponseController(w)
	for {
		select {
		case <-r.Context().Done():
			return
		case chunk, ok := <-data:
			if !ok {
				return
			}
			_ = rc.SetWriteDeadline(time.Now().Add(30 * time.Second))
			if _, err := w.Write(chunk); err != nil {
				return
			}
			_ = rc.Flush()
		}
	}
}

func (p *Player) join(id string) (<-chan []byte, func()) {
	p.mu.Lock()
	defer p.mu.Unlock()
	h := p.hubs[id]
	if h == nil {
		ctx, cancel := context.WithCancel(context.Background())
		h = &hub{cancel: cancel, subs: map[chan []byte]struct{}{}, emptySince: time.Now()}
		if p.hubs == nil {
			p.hubs = map[string]*hub{}
		}
		p.hubs[id] = h
		go p.run(ctx, id, h)
	}
	c := h.subscribe()
	return c, func() { h.unsubscribe(c) }
}

func (p *Player) run(ctx context.Context, id string, h *hub) {
	p.Log.Info("channel on air", "channel", id, "encoder", p.Encoder)
	defer func() {
		p.mu.Lock()
		if p.hubs[id] == h {
			delete(p.hubs, id)
		}
		p.mu.Unlock()
		h.cancel()
		h.close()
		p.Log.Info("channel off air", "channel", id)
	}()
	go func() { // stop when nobody is left
		t := time.NewTicker(time.Second)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				if h.idleFor() > idle {
					// Off the list first, so someone tuning in now starts a new one.
					p.mu.Lock()
					if h.idleFor() > idle {
						if p.hubs[id] == h {
							delete(p.hubs, id)
						}
						h.cancel()
					}
					p.mu.Unlock()
				}
			}
		}
	}()

	began := time.Now()
	pos := began // the moment in the plan being encoded
	for ctx.Err() == nil {
		if time.Since(pos) > 10*time.Second {
			pos = time.Now() // fell behind (the machine slept): back to the schedule
		}
		e, x, mark, err := p.plan(id, pos)
		if err != nil {
			p.Log.Warn("channel stopped", "channel", id, "err", err.Error())
			return
		}
		length := e.Stop.Sub(pos)
		if length < 40*time.Millisecond {
			pos = e.Stop
			continue
		}
		// Files start with a burst, so wait when the stream is already far enough ahead.
		if ahead := time.Until(pos) - lead; ahead > 0 {
			select {
			case <-ctx.Done():
				return
			case <-time.After(ahead):
			}
		}
		job := job{length: length, offset: pos.Sub(began) + clockBase, burst: lead - time.Until(pos), mark: mark}
		if e.Kind != Gap {
			job.in = e.In + pos.Sub(e.Start).Seconds()
			job.input, job.headers, err = p.Open(x)
			job.silent = x.Silent || p.isSilent(x.ID)
			if err == nil {
				err = p.encode(ctx, job, h)
			}
			if err != nil && !job.silent && strings.Contains(err.Error(), "matches no streams") {
				p.setSilent(x.ID)
				continue // again, with silence for its sound
			}
			if err != nil && ctx.Err() == nil {
				p.Log.Warn("can't play this; showing black until the next one", "channel", id, "title", x.Title, "err", err.Error())
				// Part of it may have gone out: pick up at the clock.
				if at := time.Now().Add(lead / 2); at.After(pos) {
					pos = at
				}
				if pos.Before(e.Stop) {
					job.input, job.length, job.offset, job.burst = "", e.Stop.Sub(pos), pos.Sub(began)+clockBase, lead-time.Until(pos)
					job.mark = nil
					err = p.encode(ctx, job, h)
				} else {
					err = nil
				}
			}
		} else {
			err = p.encode(ctx, job, h)
		}
		if err != nil {
			if ctx.Err() == nil {
				p.Log.Error("the encoder doesn't work", "channel", id, "encoder", p.Encoder, "err", err.Error())
			}
			return
		}
		if e.Stop.After(pos) {
			pos = e.Stop
		}
	}
}

func (p *Player) isSilent(id string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.silent[id]
}

func (p *Player) setSilent(id string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.silent == nil {
		p.silent = map[string]bool{}
	}
	p.silent[id] = true
}

// job is one stretch of one file (or black, without an input).
type job struct {
	input, headers string
	in             float64
	length         time.Duration
	offset         time.Duration
	burst          time.Duration
	silent         bool
	mark           *store.Watermark
}

// head is how much of it to encode at once, before keeping to the clock.
func (j job) head() time.Duration { return max(time.Second, j.burst) }

func (p *Player) args(j job) []string {
	num := func(d time.Duration) string { return strconv.FormatFloat(d.Seconds(), 'f', 3, 64) }
	var pace []string
	if p.ffmpegPaces() {
		pace = []string{"-readrate", "1", "-readrate_initial_burst", strconv.FormatFloat(j.head().Seconds(), 'f', 1, 64)}
	}
	size := fmt.Sprintf("%dx%d", p.Width, p.Height)
	silence := []string{"-f", "lavfi", "-i", "anullsrc=r=48000:cl=stereo"}

	args := []string{"-hide_banner", "-loglevel", "error", "-nostdin"}
	if p.Encoder == "h264_vaapi" {
		args = append(args, "-vaapi_device", p.Device)
	}
	args = append(args, pace...)
	graph := ""
	if j.input == "" {
		args = append(args, "-f", "lavfi", "-i", fmt.Sprintf("color=c=black:s=%s:r=%d", size, frameRate))
		args = append(args, silence...)
		graph = "[0:v]format=yuv420p[v0];[1:a]anull[a]"
	} else {
		if j.headers != "" {
			args = append(args, "-headers", j.headers, "-reconnect", "1", "-reconnect_delay_max", "5", "-rw_timeout", "15000000")
		}
		if j.in > 0.01 {
			args = append(args, "-ss", strconv.FormatFloat(j.in, 'f', 3, 64))
		}
		args = append(args, "-i", j.input)
		graph = fmt.Sprintf("[0:V:0]yadif=deint=interlaced,scale=%d:%d:force_original_aspect_ratio=decrease:force_divisible_by=2,"+
			"pad=%d:%d:-1:-1,setsar=1,fps=%d,format=yuv420p,tpad=stop=-1[v0];", p.Width, p.Height, p.Width, p.Height, frameRate)
		next := 1
		if j.silent {
			args = append(args, silence...)
			graph += "[1:a]anull[a]"
			next = 2
		} else {
			graph += "[0:a:0]aresample=48000:async=1:first_pts=0,aformat=sample_fmts=fltp:channel_layouts=stereo,apad[a]"
		}
		if image := p.watermark(j.mark); image != "" {
			args = append(args, "-i", image)
			x, y := "W-w-W*0.03", "H-h-H*0.05"
			if strings.Contains(j.mark.Position, "left") {
				x = "W*0.03"
			}
			if strings.Contains(j.mark.Position, "top") {
				y = "H*0.05"
			}
			graph += fmt.Sprintf(";[%d:v]format=rgba,scale=%d:-1,colorchannelmixer=aa=%.2f[wm];[v0][wm]overlay=x=%s:y=%s:format=auto,format=yuv420p[v1]",
				next, p.Width*j.mark.Width/100, j.mark.Opacity, x, y)
		}
	}
	from := "[v0]"
	if strings.HasSuffix(graph, "[v1]") {
		from = "[v1]"
	}
	if p.Encoder == "h264_vaapi" {
		graph += ";" + from + "format=nv12,hwupload[v]"
	} else {
		graph += ";" + from + "null[v]"
	}
	args = append(args, "-filter_complex", graph, "-map", "[v]", "-map", "[a]", "-t", num(j.length), "-c:v", p.Encoder)
	switch p.Encoder {
	case "libx264":
		args = append(args, "-preset", "veryfast", "-profile:v", "high", "-sc_threshold", "0")
	case "h264_nvenc":
		args = append(args, "-preset", "p4", "-profile:v", "high", "-rc", "vbr", "-forced-idr", "1", "-no-scenecut", "1")
	}
	rate := strconv.Itoa(p.Kbps) + "k"
	return append(args, "-b:v", rate, "-maxrate", rate, "-bufsize", strconv.Itoa(p.Kbps*2)+"k",
		"-bf", "0", "-g", strconv.Itoa(frameRate*gopSec), "-force_key_frames", fmt.Sprintf("expr:gte(t,n_forced*%d)", gopSec),
		"-c:a", "aac", "-b:a", "192k", "-ar", "48000", "-ac", "2",
		"-output_ts_offset", num(j.offset), "-muxdelay", "0", "-muxpreload", "0",
		"-mpegts_flags", "+resend_headers+pat_pmt_at_frames+initial_discontinuity", "-f", "mpegts", "pipe:1")
}

func (p *Player) encode(ctx context.Context, j job, h *hub) error {
	// A stuck source mustn't hold the channel up.
	ctx, cancel := context.WithTimeout(ctx, j.length+30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, p.FFmpeg, p.args(j)...)
	cmd.WaitDelay = 5 * time.Second
	var errs tail
	cmd.Stderr = &errs
	out, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	h.begin()
	began, first, own := time.Now(), int64(-1), !p.ffmpegPaces()
	buf := make([]byte, packet*348) // 64 KB of whole packets
	total := 0
	for {
		n, err := io.ReadAtLeast(out, buf, packet)
		if n > 0 {
			// Finish a packet cut in two.
			if rest := n % packet; rest != 0 {
				m, _ := io.ReadFull(out, buf[n:n+packet-rest])
				n += m
			}
			h.send(buf[:n-n%packet])
			total += n
			if at := clock(buf[:n-n%packet]); own && at >= 0 {
				if first < 0 {
					first = at
				}
				// The clock is 33 bits. Not reading makes ffmpeg wait.
				sent := time.Duration((at-first)&(1<<33-1)) * time.Second / 90000
				if early := sent - j.head() - time.Since(began); early > 0 && sent <= j.length+time.Minute {
					select {
					case <-ctx.Done():
					case <-time.After(early):
					}
				}
			}
		}
		if err != nil {
			break
		}
	}
	err = cmd.Wait()
	if err != nil {
		return fmt.Errorf("%w: %s", err, strings.TrimSpace(string(errs)))
	}
	if total == 0 {
		return errors.New("it produced no video")
	}
	return nil
}

// clock is the last clock reference (PCR, in 1/90000 s) in whole MPEG-TS packets, or -1.
func clock(b []byte) int64 {
	at := int64(-1)
	for ; len(b) >= packet; b = b[packet:] {
		// An adaptation field that is long enough and says it has one.
		if b[0] == 0x47 && b[3]&0x20 != 0 && b[4] >= 7 && b[5]&0x10 != 0 {
			at = int64(b[6])<<25 | int64(b[7])<<17 | int64(b[8])<<9 | int64(b[9])<<1 | int64(b[10])>>7
		}
	}
	return at
}

// tail keeps the end of what's written to it.
type tail []byte

func (t *tail) Write(b []byte) (int, error) {
	*t = append(*t, b...)
	if len(*t) > 2000 {
		*t = (*t)[len(*t)-2000:]
	}
	return len(b), nil
}

// watermark is a local file for a watermark, downloaded the first time. "" without one.
func (p *Player) watermark(w *store.Watermark) string {
	if w == nil {
		return ""
	}
	if !strings.HasPrefix(w.Image, "http://") && !strings.HasPrefix(w.Image, "https://") {
		if _, err := os.Stat(w.Image); err != nil {
			return ""
		}
		return w.Image
	}
	path := filepath.Join(p.Cache, "watermark-"+fmt.Sprintf("%x", hash(w.Image)))
	if _, err := os.Stat(path); err == nil {
		return path
	}
	client := http.Client{Timeout: 10 * time.Second}
	resp, err := client.Get(w.Image)
	if err != nil {
		return ""
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 10<<20))
	if err != nil || resp.StatusCode != http.StatusOK || !strings.HasPrefix(http.DetectContentType(raw), "image/") {
		return ""
	}
	if os.WriteFile(path, raw, 0o600) != nil {
		return ""
	}
	return path
}
