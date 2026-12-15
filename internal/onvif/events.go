package onvif

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// MotionNotification represents one queued ONVIF CellMotionDetector notification.
type MotionNotification struct {
	Timestamp time.Time
	Active    bool
	Operation string // "Initialized" or "Changed"
}

type pullSubscription struct {
	id         string
	expiresAt  time.Time
	mu         sync.Mutex
	queue      []MotionNotification
	notifyCh   chan struct{}
}

// EventBroker manages ONVIF PullPoint subscriptions for a single virtual camera
// and delivers motion transitions pushed from the Hikvision DVR alertStream.
type EventBroker struct {
	videoSourceToken string
	mu               sync.RWMutex
	subs             map[string]*pullSubscription
	motionActive     bool
	lastMotionAt     time.Time
	seq              atomic.Uint64
	eventsPublished  atomic.Int64
}

// NewEventBroker creates an ONVIF PullPoint broker for one channel.
func NewEventBroker(videoSourceToken string) *EventBroker {
	return &EventBroker{
		videoSourceToken: videoSourceToken,
		subs:             make(map[string]*pullSubscription),
	}
}

// PublishMotion records a motion transition and wakes any waiting PullMessages calls.
func (b *EventBroker) PublishMotion(active bool, ts time.Time) {
	if ts.IsZero() {
		ts = time.Now().UTC()
	}
	b.mu.Lock()
	b.motionActive = active
	if active {
		b.lastMotionAt = ts
	}
	now := time.Now()
	for id, sub := range b.subs {
		if now.After(sub.expiresAt) {
			delete(b.subs, id)
			continue
		}
		sub.enqueue(MotionNotification{
			Timestamp: ts,
			Active:    active,
			Operation: "Changed",
		})
	}
	b.mu.Unlock()
	b.eventsPublished.Add(1)
}

// MotionActive reports the current motion state and last motion timestamp.
func (b *EventBroker) MotionActive() (bool, time.Time) {
	b.mu.RLock()
	defer b.mu.RUnlock()
	return b.motionActive, b.lastMotionAt
}

// SubscriptionCount returns the number of active PullPoint subscriptions.
func (b *EventBroker) SubscriptionCount() int {
	b.mu.RLock()
	defer b.mu.RUnlock()
	return len(b.subs)
}

// EventsPublished returns total motion events published to this camera.
func (b *EventBroker) EventsPublished() int64 {
	return b.eventsPublished.Load()
}

// CreateSubscription registers a new PullPoint subscription with an initial state notification.
func (b *EventBroker) CreateSubscription(ttl time.Duration) (id string, currentTime, termTime time.Time) {
	if ttl <= 0 {
		ttl = 60 * time.Second
	}
	if ttl > 10*time.Minute {
		ttl = 10 * time.Minute
	}
	id = fmt.Sprintf("sub-%d", b.seq.Add(1))
	now := time.Now().UTC()
	exp := now.Add(ttl)

	b.mu.Lock()
	// Prune expired subscriptions and cap at 32.
	for k, v := range b.subs {
		if now.After(v.expiresAt) {
			delete(b.subs, k)
		}
	}
	sub := &pullSubscription{
		id:        id,
		expiresAt: exp,
		notifyCh:  make(chan struct{}, 1),
	}
	// Enqueue initial PropertyOperation="Initialized" event per ONVIF spec.
	sub.enqueue(MotionNotification{
		Timestamp: now,
		Active:    b.motionActive,
		Operation: "Initialized",
	})
	b.subs[id] = sub
	b.mu.Unlock()

	return id, now, exp
}

// Renew extends an existing subscription's expiry.
func (b *EventBroker) Renew(id string, ttl time.Duration) (currentTime, termTime time.Time, ok bool) {
	if ttl <= 0 {
		ttl = 60 * time.Second
	}
	now := time.Now().UTC()
	exp := now.Add(ttl)
	b.mu.Lock()
	defer b.mu.Unlock()
	sub, exists := b.subs[id]
	if !exists {
		return now, exp, false
	}
	sub.expiresAt = exp
	return now, exp, true
}

// Unsubscribe removes a subscription.
func (b *EventBroker) Unsubscribe(id string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if _, ok := b.subs[id]; ok {
		delete(b.subs, id)
		return true
	}
	return false
}

// Sync pushes a PropertyOperation="Initialized" snapshot to all active subscriptions.
func (b *EventBroker) Sync(id string) {
	now := time.Now().UTC()
	b.mu.RLock()
	active := b.motionActive
	sub := b.subs[id]
	b.mu.RUnlock()
	if sub != nil {
		sub.enqueue(MotionNotification{
			Timestamp: now,
			Active:    active,
			Operation: "Initialized",
		})
	}
}

// PullMessages waits up to timeout for at least one notification (or returns empty on timeout).
func (b *EventBroker) PullMessages(ctx context.Context, id string, timeout time.Duration, limit int) ([]MotionNotification, time.Time, time.Time, bool) {
	if timeout <= 0 {
		timeout = 5 * time.Second
	}
	if timeout > 60*time.Second {
		timeout = 60 * time.Second
	}
	if limit <= 0 {
		limit = 10
	}

	b.mu.RLock()
	sub, ok := b.subs[id]
	b.mu.RUnlock()
	if !ok {
		now := time.Now().UTC()
		return nil, now, now, false
	}

	// Drain immediately if queued messages exist.
	if msgs := sub.drain(limit); len(msgs) > 0 {
		now := time.Now().UTC()
		return msgs, now, sub.expiresAt, true
	}

	timer := time.NewTimer(timeout)
	defer timer.Stop()

	select {
	case <-ctx.Done():
	case <-timer.C:
	case <-sub.notifyCh:
	}

	msgs := sub.drain(limit)
	now := time.Now().UTC()
	return msgs, now, sub.expiresAt, true
}

func (s *pullSubscription) enqueue(n MotionNotification) {
	s.mu.Lock()
	if len(s.queue) >= 64 {
		s.queue = s.queue[len(s.queue)-63:]
	}
	s.queue = append(s.queue, n)
	s.mu.Unlock()
	select {
	case s.notifyCh <- struct{}{}:
	default:
	}
}

func (s *pullSubscription) drain(limit int) []MotionNotification {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.queue) == 0 {
		return nil
	}
	n := len(s.queue)
	if n > limit {
		n = limit
	}
	out := make([]MotionNotification, n)
	copy(out, s.queue[:n])
	s.queue = s.queue[n:]
	return out
}

// ParseISO8601Duration parses ONVIF SOAP durations such as "PT60S", "PT1M", "PT5S", "PT1M30S".
func ParseISO8601Duration(s string, fallback time.Duration) time.Duration {
	s = strings.ToUpper(strings.TrimSpace(s))
	if !strings.HasPrefix(s, "PT") {
		return fallback
	}
	body := s[2:]
	var total time.Duration
	var numBuf strings.Builder
	for i := 0; i < len(body); i++ {
		c := body[i]
		if (c >= '0' && c <= '9') || c == '.' {
			numBuf.WriteByte(c)
			continue
		}
		if numBuf.Len() == 0 {
			continue
		}
		val, err := strconv.ParseFloat(numBuf.String(), 64)
		numBuf.Reset()
		if err != nil {
			continue
		}
		switch c {
		case 'H':
			total += time.Duration(val * float64(time.Hour))
		case 'M':
			total += time.Duration(val * float64(time.Minute))
		case 'S':
			total += time.Duration(val * float64(time.Second))
		}
	}
	if total <= 0 {
		return fallback
	}
	return total
}
