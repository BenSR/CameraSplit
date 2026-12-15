package dvrport

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"sync"
	"sync/atomic"
	"time"
)

// WebProxy exposes the isolated Hikvision DVR's HTTP admin interface on a chosen uplink port
// (e.g. :8091 -> http://<dvr.host>:<dvr.http_port>) so the user can configure the DVR from their
// main LAN without ever bridging the Hikvision onto the network.
type WebProxy struct {
	listenAddr string
	targetURL  *url.URL
	logger     *slog.Logger

	ln     net.Listener
	srv    *http.Server
	reqs   atomic.Int64
}

// NewWebProxy builds a reverse proxy forwarding HTTP (including Digest auth & ISAPI) to the DVR.
func NewWebProxy(listenAddr, dvrHost string, dvrHTTPPort int, logger *slog.Logger) (*WebProxy, error) {
	if dvrHTTPPort <= 0 {
		dvrHTTPPort = 80
	}
	target, err := url.Parse(fmt.Sprintf("http://%s:%d", dvrHost, dvrHTTPPort))
	if err != nil {
		return nil, err
	}
	if logger == nil {
		logger = slog.Default()
	}

	wp := &WebProxy{
		listenAddr: listenAddr,
		targetURL:  target,
		logger:     logger.With("component", "dvr-web-proxy"),
	}

	rp := &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(target)
			pr.Out.Host = target.Host
		},
		FlushInterval: 100 * time.Millisecond,
		Transport: &http.Transport{
			DialContext: (&net.Dialer{
				Timeout:   8 * time.Second,
				KeepAlive: 30 * time.Second,
			}).DialContext,
			ResponseHeaderTimeout: 30 * time.Second,
			IdleConnTimeout:       90 * time.Second,
		},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			wp.logger.Debug("DVR web proxy upstream error", "path", r.URL.Path, "error", err)
			http.Error(w, fmt.Sprintf("Hikvision DVR (%s) unreachable: %v", target.Host, err), http.StatusBadGateway)
		},
	}

	wp.srv = &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			wp.reqs.Add(1)
			rp.ServeHTTP(w, r)
		}),
		ReadHeaderTimeout: 15 * time.Second,
		IdleTimeout:       90 * time.Second,
	}
	return wp, nil
}

// Start opens the reverse proxy listener.
func (p *WebProxy) Start() error {
	ln, err := net.Listen("tcp", p.listenAddr)
	if err != nil {
		return fmt.Errorf("DVR web proxy listen %s: %w", p.listenAddr, err)
	}
	p.ln = ln
	p.logger.Info("DVR admin web proxy listening", "listen", ln.Addr().String(), "target", p.targetURL.String())
	go func() {
		if err := p.srv.Serve(ln); err != nil && err != http.ErrServerClosed {
			p.logger.Error("DVR web proxy stopped unexpectedly", "error", err)
		}
	}()
	return nil
}

// Addr returns the bound listener address.
func (p *WebProxy) Addr() string {
	if p.ln != nil {
		return p.ln.Addr().String()
	}
	return p.listenAddr
}

// Requests returns the total proxied HTTP request count.
func (p *WebProxy) Requests() int64 {
	return p.reqs.Load()
}

// Stop gracefully shuts down the reverse proxy.
func (p *WebProxy) Stop(ctx context.Context) error {
	if p.srv == nil {
		return nil
	}
	return p.srv.Shutdown(ctx)
}

// TCPProxy forwards an arbitrary TCP port (such as Hikvision SDK port 8000 for iVMS-4200) to the DVR.
type TCPProxy struct {
	listenAddr   string
	upstreamAddr string
	logger       *slog.Logger

	ln     net.Listener
	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup
}

// NewTCPProxy constructs a lightweight TCP forwarder to the isolated DVR.
func NewTCPProxy(listenAddr, upstreamAddr string, logger *slog.Logger) *TCPProxy {
	if logger == nil {
		logger = slog.Default()
	}
	return &TCPProxy{
		listenAddr:   listenAddr,
		upstreamAddr: upstreamAddr,
		logger:       logger.With("component", "dvr-sdk-proxy"),
	}
}

// Start begins accepting TCP connections.
func (p *TCPProxy) Start(parentCtx context.Context) error {
	ln, err := net.Listen("tcp", p.listenAddr)
	if err != nil {
		return fmt.Errorf("DVR SDK proxy listen %s: %w", p.listenAddr, err)
	}
	p.ln = ln
	p.ctx, p.cancel = context.WithCancel(parentCtx)
	p.logger.Info("DVR SDK TCP proxy listening", "listen", ln.Addr().String(), "upstream", p.upstreamAddr)

	p.wg.Add(1)
	go func() {
		defer p.wg.Done()
		for {
			c, err := ln.Accept()
			if err != nil {
				if p.ctx.Err() != nil {
					return
				}
				continue
			}
			p.wg.Add(1)
			go func(client net.Conn) {
				defer p.wg.Done()
				defer client.Close()
				up, err := net.DialTimeout("tcp", p.upstreamAddr, 8*time.Second)
				if err != nil {
					return
				}
				defer up.Close()
				var copyWG sync.WaitGroup
				copyWG.Add(2)
				go func() {
					defer copyWG.Done()
					_, _ = io.Copy(up, client)
				}()
				go func() {
					defer copyWG.Done()
					_, _ = io.Copy(client, up)
				}()
				copyWG.Wait()
			}(c)
		}
	}()
	return nil
}

// Addr returns the bound listener address.
func (p *TCPProxy) Addr() string {
	if p.ln != nil {
		return p.ln.Addr().String()
	}
	return p.listenAddr
}

// Stop closes the listener and waits for connections to finish.
func (p *TCPProxy) Stop() error {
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
