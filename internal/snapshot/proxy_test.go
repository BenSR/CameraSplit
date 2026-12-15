package snapshot

import (
	"bytes"
	"context"
	"errors"
	"image/jpeg"
	"sync/atomic"
	"testing"
	"time"
)

type fakeFetcher struct {
	calls atomic.Int32
	fail  bool
}

func (f *fakeFetcher) FetchSnapshot(ctx context.Context, path string) ([]byte, string, error) {
	f.calls.Add(1)
	if f.fail {
		return nil, "", errors.New("dvr unreachable")
	}
	return renderFallbackJPEG(1), "image/jpeg", nil
}

func TestSnapshotProxyCacheAndFallback(t *testing.T) {
	ff := &fakeFetcher{}
	p := NewProxy(3, "/ISAPI/Streaming/channels/301/picture", "/ISAPI/Streaming/channels/302/picture", 500*time.Millisecond, ff)

	data1, ct1, err := p.Get(context.Background(), false)
	if err != nil || ct1 != "image/jpeg" || len(data1) < 100 {
		t.Fatalf("first fetch failed: len=%d ct=%s err=%v", len(data1), ct1, err)
	}
	if _, err := jpeg.Decode(bytes.NewReader(data1)); err != nil {
		t.Fatalf("returned bytes are not a valid JPEG: %v", err)
	}

	// Second call within TTL must hit cache
	_, _, _ = p.Get(context.Background(), false)
	if ff.calls.Load() != 1 {
		t.Fatalf("expected 1 upstream fetch (cached), got %d", ff.calls.Load())
	}
	if p.Stats().CacheHits != 1 {
		t.Fatalf("expected 1 cache hit, got %d", p.Stats().CacheHits)
	}

	// Fallback returns valid JPEG when DVR errors
	ff2 := &fakeFetcher{fail: true}
	p2 := NewProxy(4, "/ISAPI/Streaming/channels/401/picture", "", 0, ff2)
	fb, ct2, err := p2.Get(context.Background(), false)
	if err != nil || ct2 != "image/jpeg" {
		t.Fatalf("fallback failed: ct=%s err=%v", ct2, err)
	}
	if _, err := jpeg.Decode(bytes.NewReader(fb)); err != nil {
		t.Fatalf("fallback is not valid JPEG: %v", err)
	}
	if p2.Stats().FallbackCount != 1 {
		t.Fatalf("expected fallback_count=1, got %d", p2.Stats().FallbackCount)
	}
}
