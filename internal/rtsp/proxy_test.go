package rtsp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"io"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/BenSR/CameraSplit/internal/config"
)

func TestRTSPPassthroughProxy(t *testing.T) {
	// Mock DVR RTSP server echoing an RTSP OPTIONS response and binary RTP frame
	upstream, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer upstream.Close()

	go func() {
		conn, err := upstream.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		buf := make([]byte, 4096)
		n, err := conn.Read(buf)
		if err != nil {
			return
		}
		if strings.Contains(string(buf[:n]), "/Streaming/Channels/101") {
			_, _ = conn.Write([]byte("RTSP/1.0 200 OK\r\nCSeq: 1\r\nPublic: OPTIONS, DESCRIBE, SETUP, PLAY, TEARDOWN\r\n\r\n"))
		}
	}()

	p := NewProxy(ProxyConfig{
		ChannelID:    1,
		ListenAddr:   "127.0.0.1:0",
		UpstreamAddr: upstream.Addr().String(),
		Mode:         config.RTSPModePassthrough,
		DialTimeout:  3 * time.Second,
	}, nil)
	if err := p.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer p.Stop()

	c, err := net.DialTimeout("tcp", p.Addr(), 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	_, _ = c.Write([]byte("OPTIONS rtsp://127.0.0.1:8555/Streaming/Channels/101 RTSP/1.0\r\nCSeq: 1\r\n\r\n"))
	resp, err := bufio.NewReader(c).ReadString('\n')
	if err != nil || !strings.HasPrefix(resp, "RTSP/1.0 200 OK") {
		t.Fatalf("unexpected passthrough response: %q (err=%v)", resp, err)
	}
}

func TestRTSPRewriteProxyWithInterleavedRTP(t *testing.T) {
	upstream, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer upstream.Close()

	gotRequestLine := make(chan string, 1)
	go func() {
		conn, err := upstream.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		br := bufio.NewReader(conn)
		reqLine, err := br.ReadString('\n')
		if err != nil {
			return
		}
		gotRequestLine <- reqLine
		for {
			l, err := br.ReadString('\n')
			if err != nil || strings.TrimSpace(l) == "" {
				break
			}
		}
		// Send RTSP 200 OK with Content-Base + one interleaved RTP packet
		_, _ = conn.Write([]byte("RTSP/1.0 200 OK\r\nCSeq: 1\r\nContent-Base: rtsp://" + upstream.Addr().String() + "/Streaming/Channels/701/\r\nContent-Length: 0\r\n\r\n"))
		payload := []byte("RTP-H264-FRAME-DATA")
		hdr := [4]byte{'$', 0, 0, 0}
		binary.BigEndian.PutUint16(hdr[2:4], uint16(len(payload)))
		_, _ = conn.Write(hdr[:])
		_, _ = conn.Write(payload)
	}()

	p := NewProxy(ProxyConfig{
		ChannelID:      7,
		ListenAddr:     "127.0.0.1:0",
		UpstreamAddr:   upstream.Addr().String(),
		AdvertiseHost:  "192.168.1.99",
		AdvertisePort:  8561,
		Mode:           config.RTSPModeRewrite,
		MainSourcePath: "/Streaming/Channels/701",
		SubSourcePath:  "/Streaming/Channels/702",
	}, nil)
	if err := p.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer p.Stop()

	c, err := net.DialTimeout("tcp", p.Addr(), 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	_, _ = c.Write([]byte("DESCRIBE rtsp://192.168.1.99:8561/ch7/main RTSP/1.0\r\nCSeq: 1\r\n\r\n"))

	select {
	case reqLine := <-gotRequestLine:
		if !strings.Contains(reqLine, "/Streaming/Channels/701") {
			t.Fatalf("expected rewritten path /Streaming/Channels/701, got: %q", reqLine)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for upstream RTSP request")
	}

	br := bufio.NewReader(c)
	var hdrs strings.Builder
	for {
		line, err := br.ReadString('\n')
		if err != nil {
			t.Fatalf("reading RTSP headers: %v", err)
		}
		hdrs.WriteString(line)
		if strings.TrimSpace(line) == "" {
			break
		}
	}
	if !strings.Contains(hdrs.String(), "Content-Base: rtsp://192.168.1.99:8561/ch7/main/") {
		t.Fatalf("Content-Base not rewritten properly: %s", hdrs.String())
	}

	var rtpHdr [4]byte
	if _, err := io.ReadFull(br, rtpHdr[:]); err != nil {
		t.Fatalf("reading interleaved RTP header: %v", err)
	}
	if rtpHdr[0] != '$' {
		t.Fatalf("expected '$' magic byte, got %x", rtpHdr[0])
	}
	rtpLen := binary.BigEndian.Uint16(rtpHdr[2:4])
	rtpBody := make([]byte, rtpLen)
	if _, err := io.ReadFull(br, rtpBody); err != nil {
		t.Fatalf("reading interleaved RTP body: %v", err)
	}
	if !bytes.Equal(rtpBody, []byte("RTP-H264-FRAME-DATA")) {
		t.Fatalf("unexpected RTP payload: %q", string(rtpBody))
	}
}
