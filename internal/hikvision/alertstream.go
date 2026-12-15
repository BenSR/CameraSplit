package hikvision

import (
	"bufio"
	"bytes"
	"context"
	"encoding/xml"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

// MotionEvent represents a single motion detection transition emitted by the DVR.
type MotionEvent struct {
	ChannelID   int       `json:"channel_id"`
	EventType   string    `json:"event_type"`
	Active      bool      `json:"active"`
	Description string    `json:"description,omitempty"`
	Timestamp   time.Time `json:"timestamp"`
}

// AlertStreamListener opens a single persistent HTTP connection to the Hikvision DVR's
// /ISAPI/Event/notification/alertStream and demultiplexes per-channel motion events
// to all 16 virtual ONVIF cameras without consuming extra DVR connections.
type AlertStreamListener struct {
	host     string
	httpPort int
	digest   *DigestClient
	onEvent  func(MotionEvent)
	logger   *slog.Logger

	connected   atomic.Bool
	eventsTotal atomic.Int64
}

type xmlAlertNotification struct {
	ChannelID        string `xml:"channelID"`
	DynChannelID     string `xml:"dynChannelID"`
	EventType        string `xml:"eventType"`
	EventState       string `xml:"eventState"`
	EventDescription string `xml:"eventDescription"`
}

// NewAlertStreamListener creates a resilient alertStream reader for a Hikvision DVR.
func NewAlertStreamListener(host string, httpPort int, username, password string, onEvent func(MotionEvent), logger *slog.Logger) *AlertStreamListener {
	if httpPort <= 0 {
		httpPort = 80
	}
	if logger == nil {
		logger = slog.Default()
	}
	httpClient := &http.Client{
		Transport: &http.Transport{
			ResponseHeaderTimeout: 15 * time.Second,
			IdleConnTimeout:       90 * time.Second,
		},
	}
	return &AlertStreamListener{
		host:     host,
		httpPort: httpPort,
		digest:   NewDigestClient(httpClient, username, password),
		onEvent:  onEvent,
		logger:   logger,
	}
}

// Connected reports whether the alertStream connection to the DVR is currently active.
func (a *AlertStreamListener) Connected() bool {
	return a.connected.Load()
}

// EventsTotal returns the total number of motion events dispatched since startup.
func (a *AlertStreamListener) EventsTotal() int64 {
	return a.eventsTotal.Load()
}

// Run loops with exponential backoff until ctx is canceled.
func (a *AlertStreamListener) Run(ctx context.Context) {
	backoff := 2 * time.Second
	const maxBackoff = 30 * time.Second

	for {
		if ctx.Err() != nil {
			a.connected.Store(false)
			return
		}
		err := a.streamOnce(ctx)
		a.connected.Store(false)
		if ctx.Err() != nil {
			return
		}
		a.logger.Warn("Hikvision alertStream disconnected, retrying", "error", err, "backoff", backoff)
		select {
		case <-ctx.Done():
			return
		case <-time.After(backoff):
		}
		backoff *= 2
		if backoff > maxBackoff {
			backoff = maxBackoff
		}
	}
}

var (
	alertOpenTag  = []byte("<EventNotificationAlert")
	alertCloseTag = []byte("</EventNotificationAlert>")
)

func (a *AlertStreamListener) streamOnce(ctx context.Context) error {
	url := fmt.Sprintf("http://%s:%d/ISAPI/Event/notification/alertStream", a.host, a.httpPort)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	resp, err := a.digest.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("alertStream HTTP %d", resp.StatusCode)
	}

	a.connected.Store(true)
	a.logger.Info("Connected to Hikvision ISAPI alertStream", "url", url)

	// Stream-frame <EventNotificationAlert ...>...</EventNotificationAlert> directly.
	// Unlike multipart.Reader (which blocks waiting for the NEXT --boundary), this dispatches
	// motion alerts the instant </EventNotificationAlert> arrives over the wire.
	reader := bufio.NewReaderSize(resp.Body, 16<<10)
	var acc []byte
	chunk := make([]byte, 4096)

	for {
		n, err := reader.Read(chunk)
		if n > 0 {
			acc = append(acc, chunk[:n]...)
			for {
				start := bytes.Index(acc, alertOpenTag)
				if start < 0 {
					// Keep only a small tail in case alertOpenTag spans chunks.
					if len(acc) > len(alertOpenTag) {
						acc = append(acc[:0], acc[len(acc)-len(alertOpenTag):]...)
					}
					break
				}
				if start > 0 {
					acc = append(acc[:0], acc[start:]...)
				}
				end := bytes.Index(acc, alertCloseTag)
				if end < 0 {
					// Prevent unbounded memory growth on malformed input.
					if len(acc) > 256<<10 {
						acc = acc[:0]
					}
					break
				}
				endPos := end + len(alertCloseTag)
				doc := make([]byte, endPos)
				copy(doc, acc[:endPos])
				acc = append(acc[:0], acc[endPos:]...)
				a.handleAlertXML(doc)
			}
		}
		if err != nil {
			return err
		}
	}
}

func (a *AlertStreamListener) handleAlertXML(raw []byte) {
	if len(raw) == 0 {
		return
	}
	var alert xmlAlertNotification
	if err := xml.Unmarshal(raw, &alert); err != nil {
		return
	}

	et := strings.ToLower(strings.TrimSpace(alert.EventType))
	if et != "vmd" && et != "linedetection" && et != "fielddetection" && et != "regionentrance" && et != "regionexiting" {
		return
	}

	chStr := strings.TrimSpace(alert.ChannelID)
	if chStr == "" {
		chStr = strings.TrimSpace(alert.DynChannelID)
	}
	chID, err := strconv.Atoi(chStr)
	if err != nil || chID <= 0 {
		return
	}

	active := strings.EqualFold(strings.TrimSpace(alert.EventState), "active")
	a.eventsTotal.Add(1)
	if a.onEvent != nil {
		a.onEvent(MotionEvent{
			ChannelID:   chID,
			EventType:   alert.EventType,
			Active:      active,
			Description: strings.TrimSpace(alert.EventDescription),
			Timestamp:   time.Now().UTC(),
		})
	}
}
