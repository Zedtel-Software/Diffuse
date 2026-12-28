package station

import (
	"context"
	"hash/fnv"
	"sync"
	"time"
)

const (
	packet   = 188   // bytes in an MPEG-TS packet
	videoPID = 0x100 // the first stream ffmpeg writes
	keepGOPs = 4
)

func hash(s string) uint64 {
	h := fnv.New64a()
	_, _ = h.Write([]byte(s))
	return h.Sum64()
}

// hub hands one encoder's output to every viewer. It keeps the last few seconds, cut at
// keyframes, so a new viewer starts at once with a clean picture.
type hub struct {
	cancel context.CancelFunc

	mu         sync.Mutex
	subs       map[chan []byte]struct{}
	emptySince time.Time
	closed     bool

	gops  [][]byte // the last ones; the final one is still growing
	pat   int      // where the tables before the next frame begin in the last GOP, or -1
	first bool     // no keyframe seen yet
}

func (h *hub) subscribe() chan []byte {
	h.mu.Lock()
	defer h.mu.Unlock()
	c := make(chan []byte, 1024)
	if h.closed {
		close(c)
		return c
	}
	for _, g := range h.gops {
		if len(g) > 0 {
			c <- append([]byte(nil), g...)
		}
	}
	h.subs[c] = struct{}{}
	return c
}

func (h *hub) unsubscribe(c chan []byte) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if _, ok := h.subs[c]; ok {
		delete(h.subs, c)
		h.emptySince = time.Now()
	}
}

func (h *hub) idleFor() time.Duration {
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.subs) > 0 {
		return 0
	}
	return time.Since(h.emptySince)
}

func (h *hub) close() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.closed = true
	for c := range h.subs {
		close(c)
		delete(h.subs, c)
	}
}

// begin is called before each file: its tables come first.
func (h *hub) begin() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.pat = -1
}

// send passes whole packets on.
func (h *hub) send(data []byte) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.gops == nil {
		h.gops, h.pat = [][]byte{nil}, -1
	}
	for i := 0; i+packet <= len(data); i += packet {
		b := data[i : i+packet]
		cur := &h.gops[len(h.gops)-1]
		pid := int(b[1]&0x1f)<<8 | int(b[2])
		start := b[1]&0x40 != 0
		switch {
		case pid == 0:
			h.pat = len(*cur)
		case pid == videoPID && start:
			key := b[3]&0x20 != 0 && b[4] > 0 && b[5]&0x40 != 0
			if key && h.pat >= 0 {
				tables := append([]byte(nil), (*cur)[h.pat:]...)
				*cur = (*cur)[:h.pat]
				if !h.first {
					h.first = true
					h.gops[0] = nil // whatever came before the first keyframe
				}
				h.gops = append(h.gops, tables)
				if len(h.gops) > keepGOPs {
					h.gops = append([][]byte(nil), h.gops[len(h.gops)-keepGOPs:]...)
				}
				cur = &h.gops[len(h.gops)-1]
			}
			h.pat = -1
		}
		*cur = append(*cur, b...)
	}
	chunk := append([]byte(nil), data...)
	for c := range h.subs {
		select {
		case c <- chunk:
		default: // too slow to keep up: let them reconnect
			delete(h.subs, c)
			close(c)
			h.emptySince = time.Now()
		}
	}
}
