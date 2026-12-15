package snapshot

import (
	"bytes"
	"context"
	"image"
	"image/color"
	"image/jpeg"
	"sync"
	"sync/atomic"
	"time"
)

// Fetcher retrieves raw snapshot images from the DVR.
type Fetcher interface {
	FetchSnapshot(ctx context.Context, path string) ([]byte, string, error)
}

type cacheEntry struct {
	data        []byte
	contentType string
	fetchedAt   time.Time
}

// Stats reports snapshot proxy performance counters.
type Stats struct {
	LiveFetches   int64  `json:"live_fetches"`
	CacheHits     int64  `json:"cache_hits"`
	FallbackCount int64  `json:"fallback_count"`
	LastError     string `json:"last_error,omitempty"`
}

// Proxy caches JPEG snapshots fetched from a Hikvision DVR channel and serves a clean
// generated placeholder JPEG whenever the DVR is unreachable.
type Proxy struct {
	fetcher    Fetcher
	mainPath   string
	subPath    string
	channelID  int
	cacheTTL   time.Duration
	fallback   []byte

	mu    sync.Mutex
	cache map[bool]*cacheEntry

	liveFetches   atomic.Int64
	cacheHits     atomic.Int64
	fallbackCount atomic.Int64

	errMu   sync.RWMutex
	lastErr string
}

// NewProxy constructs a caching snapshot proxy for one channel.
func NewProxy(channelID int, mainPath, subPath string, cacheTTL time.Duration, fetcher Fetcher) *Proxy {
	return &Proxy{
		fetcher:   fetcher,
		mainPath:  mainPath,
		subPath:   subPath,
		channelID: channelID,
		cacheTTL:  cacheTTL,
		fallback:  renderFallbackJPEG(channelID),
		cache:     make(map[bool]*cacheEntry),
	}
}

// Get returns a JPEG snapshot for either main (isSub=false) or sub (isSub=true) stream.
func (p *Proxy) Get(ctx context.Context, isSub bool) ([]byte, string, error) {
	p.mu.Lock()
	defer p.mu.Unlock()

	if p.cacheTTL > 0 {
		if entry, ok := p.cache[isSub]; ok && time.Since(entry.fetchedAt) < p.cacheTTL {
			p.cacheHits.Add(1)
			return entry.data, entry.contentType, nil
		}
	}

	path := p.mainPath
	if isSub && p.subPath != "" {
		path = p.subPath
	}

	if p.fetcher != nil && path != "" {
		data, ct, err := p.fetcher.FetchSnapshot(ctx, path)
		if err == nil && len(data) > 0 {
			p.liveFetches.Add(1)
			p.setLastErr("")
			if ct == "" {
				ct = "image/jpeg"
			}
			p.cache[isSub] = &cacheEntry{
				data:        data,
				contentType: ct,
				fetchedAt:   time.Now(),
			}
			return data, ct, nil
		}
		if err != nil {
			p.setLastErr(err.Error())
		}
	}

	p.fallbackCount.Add(1)
	return p.fallback, "image/jpeg", nil
}

// Stats returns live counters for this snapshot proxy.
func (p *Proxy) Stats() Stats {
	p.errMu.RLock()
	le := p.lastErr
	p.errMu.RUnlock()
	return Stats{
		LiveFetches:   p.liveFetches.Load(),
		CacheHits:     p.cacheHits.Load(),
		FallbackCount: p.fallbackCount.Load(),
		LastError:     le,
	}
}

func (p *Proxy) setLastErr(s string) {
	p.errMu.Lock()
	p.lastErr = s
	p.errMu.Unlock()
}

// renderFallbackJPEG creates a valid 640x360 dark slate JPEG placeholder card
// with a distinct visual stripe encoding the channel number so UniFi Protect never gets a broken image.
func renderFallbackJPEG(channelID int) []byte {
	const w, h = 640, 360
	img := image.NewRGBA(image.Rect(0, 0, w, h))

	bg := color.RGBA{R: 15, G: 23, B: 42, A: 255}
	grid := color.RGBA{R: 30, G: 41, B: 59, A: 255}
	accent := color.RGBA{R: 56, G: 189, B: 248, A: 255}
	border := color.RGBA{R: 71, G: 85, B: 105, A: 255}

	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			c := bg
			if x%40 == 0 || y%40 == 0 {
				c = grid
			}
			if x < 4 || x >= w-4 || y < 4 || y >= h-4 {
				c = border
			}
			// Top accent bar
			if y >= 4 && y < 10 && x >= 4 && x < w-4 {
				c = accent
			}
			img.SetRGBA(x, y, c)
		}
	}

	// Draw centered camera lens icon + channel indicator dots
	cx, cy := w/2, h/2-10
	for y := cy - 36; y <= cy+36; y++ {
		for x := cx - 36; x <= cx+36; x++ {
			dx, dy := x-cx, y-cy
			d2 := dx*dx + dy*dy
			if d2 <= 36*36 && d2 >= 26*26 {
				img.SetRGBA(x, y, accent)
			} else if d2 <= 12*12 {
				img.SetRGBA(x, y, accent)
			}
		}
	}

	// Channel indicator pips along bottom center (wraps neatly into rows of 16 for >16 channels)
	count := channelID
	if count < 1 {
		count = 1
	}
	if count > 64 {
		count = 64
	}
	const perRow = 16
	rows := (count + perRow - 1) / perRow
	for r := 0; r < rows; r++ {
		inRow := perRow
		if r == rows-1 && count%perRow != 0 {
			inRow = count % perRow
		}
		startX := w/2 - (inRow*16)/2
		baseY := h - 46 - (rows-1-r)*14
		for i := 0; i < inRow; i++ {
			px := startX + i*16
			for y := baseY; y < baseY+8; y++ {
				for x := px; x < px+10; x++ {
					img.SetRGBA(x, y, accent)
				}
			}
		}
	}

	var buf bytes.Buffer
	_ = jpeg.Encode(&buf, img, &jpeg.Options{Quality: 80})
	return buf.Bytes()
}
