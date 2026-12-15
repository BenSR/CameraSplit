package rtsp

import (
	"bufio"
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/BenSR/CameraSplit/internal/config"
)

// ProxyConfig defines one virtual camera's RTSP proxy settings.
type ProxyConfig struct {
	ChannelID      int
	ListenAddr     string
	UpstreamAddr   string
	AdvertiseHost  string
	AdvertisePort  int
	Mode           string // "passthrough" or "rewrite"
	MainSourcePath string // e.g. /Streaming/Channels/101
	SubSourcePath  string // e.g. /Streaming/Channels/102
	DialTimeout    time.Duration
}

// Stats exposes live RTSP streaming metrics for one virtual camera.
type Stats struct {
	ListenAddr        string    `json:"listen_addr"`
	UpstreamAddr      string    `json:"upstream_addr"`
	Mode              string    `json:"mode"`
	ActiveConnections int64     `json:"active_connections"`
	TotalConnections  int64     `json:"total_connections"`
	BytesFromDVR      int64     `json:"bytes_from_dvr"`
	BytesToDVR        int64     `json:"bytes_to_dvr"`
	LastError         string    `json:"last_error,omitempty"`
	LastConnectedAt   time.Time `json:"last_connected_at,omitempty"`
}

// Proxy relays RTSP/RTP streams from a Hikvision DVR channel to a virtual ONVIF camera endpoint.
type Proxy struct {
	cfg    ProxyConfig
	logger *slog.Logger

	ln     net.Listener
	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup

	activeConns     atomic.Int64
	totalConns      atomic.Int64
	bytesFromDVR    atomic.Int64
	bytesToDVR      atomic.Int64
	lastConnectedAt atomic.Int64

	errMu   sync.RWMutex
	lastErr string
}

// NewProxy constructs an RTSP proxy for one virtual camera.
func NewProxy(cfg ProxyConfig, logger *slog.Logger) *Proxy {
	if cfg.Mode == "" {
		cfg.Mode = config.RTSPModePassthrough
	}
	if cfg.DialTimeout <= 0 {
		cfg.DialTimeout = 10 * time.Second
	}
	if logger == nil {
		logger = slog.Default()
	}
	return &Proxy{
		cfg:    cfg,
		logger: logger.With("component", "rtsp-proxy", "channel", cfg.ChannelID),
	}
}

// Start opens the TCP listener and begins accepting RTSP sessions.
func (p *Proxy) Start(parentCtx context.Context) error {
	ln, err := net.Listen("tcp", p.cfg.ListenAddr)
	if err != nil {
		return fmt.Errorf("RTSP listen %s (ch %d): %w", p.cfg.ListenAddr, p.cfg.ChannelID, err)
	}
	p.ln = ln
	p.ctx, p.cancel = context.WithCancel(parentCtx)

	p.wg.Add(1)
	go func() {
		defer p.wg.Done()
		p.acceptLoop()
	}()
	return nil
}

// Addr returns the bound listener address.
func (p *Proxy) Addr() string {
	if p.ln != nil {
		return p.ln.Addr().String()
	}
	return p.cfg.ListenAddr
}

// Stop closes the listener and waits for active RTSP connections to close.
func (p *Proxy) Stop() error {
	if p.cancel != nil {
		p.cancel()
	}
	var err error
	if p.ln != nil {
		err = p.ln.Close()
	}
	p.wg.Wait()
	return err
}

// Stats returns a snapshot of live proxy telemetry.
func (p *Proxy) Stats() Stats {
	p.errMu.RLock()
	le := p.lastErr
	p.errMu.RUnlock()

	var lastConn time.Time
	if ts := p.lastConnectedAt.Load(); ts > 0 {
		lastConn = time.Unix(0, ts).UTC()
	}
	return Stats{
		ListenAddr:        p.Addr(),
		UpstreamAddr:      p.cfg.UpstreamAddr,
		Mode:              p.cfg.Mode,
		ActiveConnections: p.activeConns.Load(),
		TotalConnections:  p.totalConns.Load(),
		BytesFromDVR:      p.bytesFromDVR.Load(),
		BytesToDVR:        p.bytesToDVR.Load(),
		LastError:         le,
		LastConnectedAt:   lastConn,
	}
}

func (p *Proxy) setLastErr(err error) {
	p.errMu.Lock()
	if err != nil {
		p.lastErr = err.Error()
	} else {
		p.lastErr = ""
	}
	p.errMu.Unlock()
}

func (p *Proxy) acceptLoop() {
	for {
		clientConn, err := p.ln.Accept()
		if err != nil {
			if p.ctx.Err() != nil {
				return
			}
			continue
		}
		p.wg.Add(1)
		go func(c net.Conn) {
			defer p.wg.Done()
			p.handleConn(c)
		}(clientConn)
	}
}

func (p *Proxy) handleConn(clientConn net.Conn) {
	defer clientConn.Close()
	tuneTCP(clientConn)

	p.activeConns.Add(1)
	p.totalConns.Add(1)
	p.lastConnectedAt.Store(time.Now().UnixNano())
	defer p.activeConns.Add(-1)

	dialer := &net.Dialer{Timeout: p.cfg.DialTimeout, KeepAlive: 30 * time.Second}
	upstreamConn, err := dialer.DialContext(p.ctx, "tcp", p.cfg.UpstreamAddr)
	if err != nil {
		p.setLastErr(err)
		p.logger.Warn("Failed to connect to DVR RTSP", "upstream", p.cfg.UpstreamAddr, "error", err)
		return
	}
	defer upstreamConn.Close()
	tuneTCP(upstreamConn)
	p.setLastErr(nil)

	// Close both sockets if proxy context shuts down.
	done := make(chan struct{})
	defer close(done)
	go func() {
		select {
		case <-p.ctx.Done():
			_ = clientConn.Close()
			_ = upstreamConn.Close()
		case <-done:
		}
	}()

	if p.cfg.Mode == config.RTSPModeRewrite {
		p.relayRewrite(clientConn, upstreamConn)
		return
	}
	p.relayPassthrough(clientConn, upstreamConn)
}

func (p *Proxy) relayPassthrough(clientConn, upstreamConn net.Conn) {
	var wg sync.WaitGroup
	wg.Add(2)

	// Client -> DVR
	go func() {
		defer wg.Done()
		n, _ := io.Copy(upstreamConn, clientConn)
		p.bytesToDVR.Add(n)
		if tc, ok := upstreamConn.(*net.TCPConn); ok {
			_ = tc.CloseWrite()
		}
	}()

	// DVR -> Client
	go func() {
		defer wg.Done()
		n, _ := io.Copy(clientConn, upstreamConn)
		p.bytesFromDVR.Add(n)
		if tc, ok := clientConn.(*net.TCPConn); ok {
			_ = tc.CloseWrite()
		}
	}()

	wg.Wait()
}

// relayRewrite rewrites RTSP request URLs (/chN/main -> /Streaming/Channels/N01) and Content-Base headers
// while streaming RFC 2326 interleaved binary RTP/RTCP frames ('$' + ch + len + data) verbatim.
func (p *Proxy) relayRewrite(clientConn, upstreamConn net.Conn) {
	var wg sync.WaitGroup
	wg.Add(2)

	// Client -> DVR (rewrite request line URI)
	go func() {
		defer wg.Done()
		br := bufio.NewReaderSize(clientConn, 32<<10)
		for {
			b, err := br.Peek(1)
			if err != nil {
				return
			}
			if b[0] == '$' {
				n, err := copyInterleavedFrame(upstreamConn, br)
				p.bytesToDVR.Add(n)
				if err != nil {
					return
				}
				continue
			}
			n, err := p.forwardRTSPMessage(br, upstreamConn, true)
			p.bytesToDVR.Add(n)
			if err != nil {
				return
			}
		}
	}()

	// DVR -> Client (rewrite Content-Base if present, pass interleaved RTP frames verbatim)
	go func() {
		defer wg.Done()
		br := bufio.NewReaderSize(upstreamConn, 64<<10)
		for {
			b, err := br.Peek(1)
			if err != nil {
				return
			}
			if b[0] == '$' {
				n, err := copyInterleavedFrame(clientConn, br)
				p.bytesFromDVR.Add(n)
				if err != nil {
					return
				}
				continue
			}
			n, err := p.forwardRTSPMessage(br, clientConn, false)
			p.bytesFromDVR.Add(n)
			if err != nil {
				return
			}
		}
	}()

	wg.Wait()
}

func copyInterleavedFrame(dst io.Writer, src *bufio.Reader) (int64, error) {
	var hdr [4]byte
	if _, err := io.ReadFull(src, hdr[:]); err != nil {
		return 0, err
	}
	frameLen := int64(binary.BigEndian.Uint16(hdr[2:4]))
	n1, err := dst.Write(hdr[:])
	if err != nil {
		return int64(n1), err
	}
	n2, err := io.CopyN(dst, src, frameLen)
	return int64(n1) + n2, err
}

func (p *Proxy) forwardRTSPMessage(src *bufio.Reader, dst io.Writer, isRequest bool) (int64, error) {
	startLine, err := src.ReadString('\n')
	if err != nil {
		return 0, err
	}
	if isRequest {
		startLine = p.rewriteRequestLine(startLine)
	}

	var headers []string
	contentLength := 0
	for {
		line, err := src.ReadString('\n')
		if err != nil {
			return 0, err
		}
		trimmed := strings.TrimRight(line, "\r\n")
		if trimmed == "" {
			break
		}
		low := strings.ToLower(trimmed)
		if strings.HasPrefix(low, "content-length:") {
			val := strings.TrimSpace(trimmed[len("content-length:"):])
			if n, err := strconv.Atoi(val); err == nil && n > 0 {
				contentLength = n
			}
		}
		if !isRequest && strings.HasPrefix(low, "content-base:") {
			line = p.rewriteContentBase(trimmed) + "\r\n"
		}
		headers = append(headers, line)
	}

	var sb strings.Builder
	sb.WriteString(startLine)
	for _, h := range headers {
		sb.WriteString(h)
	}
	sb.WriteString("\r\n")

	n1, err := io.WriteString(dst, sb.String())
	if err != nil {
		return int64(n1), err
	}
	var n2 int64
	if contentLength > 0 {
		n2, err = io.CopyN(dst, src, int64(contentLength))
		if err != nil {
			return int64(n1) + n2, err
		}
	}
	return int64(n1) + n2, nil
}

func (p *Proxy) rewriteRequestLine(line string) string {
	trimmed := strings.TrimRight(line, "\r\n")
	parts := strings.SplitN(trimmed, " ", 3)
	if len(parts) != 3 {
		return line
	}
	method, rawURI, proto := parts[0], parts[1], parts[2]
	u, err := url.Parse(rawURI)
	if err != nil || !strings.EqualFold(u.Scheme, "rtsp") {
		return line
	}
	u.Host = p.cfg.UpstreamAddr
	mainAlias := fmt.Sprintf("/ch%d/main", p.cfg.ChannelID)
	subAlias := fmt.Sprintf("/ch%d/sub", p.cfg.ChannelID)

	switch {
	case strings.HasPrefix(u.Path, mainAlias):
		u.Path = p.cfg.MainSourcePath + strings.TrimPrefix(u.Path, mainAlias)
	case p.cfg.SubSourcePath != "" && strings.HasPrefix(u.Path, subAlias):
		u.Path = p.cfg.SubSourcePath + strings.TrimPrefix(u.Path, subAlias)
	}
	return fmt.Sprintf("%s %s %s\r\n", method, u.String(), proto)
}

func (p *Proxy) rewriteContentBase(headerLine string) string {
	idx := strings.IndexByte(headerLine, ':')
	if idx < 0 {
		return headerLine
	}
	rawURI := strings.TrimSpace(headerLine[idx+1:])
	u, err := url.Parse(rawURI)
	if err != nil || !strings.EqualFold(u.Scheme, "rtsp") {
		return headerLine
	}
	if p.cfg.AdvertiseHost != "" && p.cfg.AdvertisePort > 0 {
		u.Host = fmt.Sprintf("%s:%d", p.cfg.AdvertiseHost, p.cfg.AdvertisePort)
	}
	switch {
	case strings.HasPrefix(u.Path, p.cfg.MainSourcePath):
		u.Path = fmt.Sprintf("/ch%d/main", p.cfg.ChannelID) + strings.TrimPrefix(u.Path, p.cfg.MainSourcePath)
	case p.cfg.SubSourcePath != "" && strings.HasPrefix(u.Path, p.cfg.SubSourcePath):
		u.Path = fmt.Sprintf("/ch%d/sub", p.cfg.ChannelID) + strings.TrimPrefix(u.Path, p.cfg.SubSourcePath)
	}
	return "Content-Base: " + u.String()
}

func tuneTCP(c net.Conn) {
	if tc, ok := c.(*net.TCPConn); ok {
		_ = tc.SetNoDelay(true)
		_ = tc.SetKeepAlive(true)
		_ = tc.SetKeepAlivePeriod(30 * time.Second)
	}
}
