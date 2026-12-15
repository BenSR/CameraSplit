package dvrport

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"testing"
	"time"
)

func buildTestDHCPRequest(msgType byte, xid []byte, mac net.HardwareAddr) []byte {
	pkt := make([]byte, 300)
	pkt[0] = dhcpOpRequest
	pkt[1] = 1
	pkt[2] = 6
	copy(pkt[4:8], xid)
	copy(pkt[28:34], mac)
	copy(pkt[236:240], dhcpMagicCookie)
	pkt[240] = dhcpOptMessageType
	pkt[241] = 1
	pkt[242] = msgType
	pkt[243] = dhcpOptEnd
	return pkt
}

func TestDHCPDiscoverAndRequestHandshake(t *testing.T) {
	_, subnet, _ := net.ParseCIDR("10.72.16.0/24")
	srv, err := NewDHCPServer(DHCPConfig{
		Interface: "enp2s0",
		ServerIP:  net.ParseIP("10.72.16.1"),
		Subnet:    subnet,
		LeaseIP:   net.ParseIP("10.72.16.10"),
		LeaseTTL:  12 * time.Hour,
	}, nil)
	if err != nil {
		t.Fatal(err)
	}

	dvrMAC, _ := net.ParseMAC("a4:14:37:aa:bb:cc")
	xid := []byte{0x12, 0x34, 0x56, 0x78}

	// 1. DHCPDISCOVER -> DHCPOFFER
	discover := buildTestDHCPRequest(dhcpMsgDiscover, xid, dvrMAC)
	offer, macStr, msgType, ok := srv.HandlePacket(discover)
	if !ok || msgType != dhcpMsgOffer || macStr != "a4:14:37:aa:bb:cc" {
		t.Fatalf("unexpected OFFER: ok=%v type=%d mac=%s", ok, msgType, macStr)
	}
	if gotIP := net.IP(offer[16:20]).String(); gotIP != "10.72.16.10" {
		t.Fatalf("offered IP = %s, want 10.72.16.10", gotIP)
	}

	// 2. DHCPREQUEST -> DHCPACK
	req := buildTestDHCPRequest(dhcpMsgRequest, xid, dvrMAC)
	ack, _, msgType, ok := srv.HandlePacket(req)
	if !ok || msgType != dhcpMsgAck {
		t.Fatalf("unexpected ACK: ok=%v type=%d", ok, msgType)
	}
	if gotIP := net.IP(ack[16:20]).String(); gotIP != "10.72.16.10" {
		t.Fatalf("acked IP = %s, want 10.72.16.10", gotIP)
	}
	if gotSrv := net.IP(ack[20:24]).String(); gotSrv != "10.72.16.1" {
		t.Fatalf("siaddr = %s, want 10.72.16.1", gotSrv)
	}
}

func TestDVRWebReverseProxy(t *testing.T) {
	mockDVR := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-DVR-Path", r.URL.Path)
		w.Header().Set("WWW-Authenticate", `Digest realm="DS-7216HUHI-K2", nonce="1234"`)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("Hikvision DS-7216HUHI-K2 Web UI"))
	}))
	defer mockDVR.Close()

	u, _ := url.Parse(mockDVR.URL)
	port, _ := strconv.Atoi(u.Port())

	wp, err := NewWebProxy("127.0.0.1:0", u.Hostname(), port, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := wp.Start(); err != nil {
		t.Fatal(err)
	}
	defer wp.Stop(context.Background())

	resp, err := http.Get("http://" + wp.Addr() + "/doc/page/login.asp")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)

	if resp.StatusCode != 200 || string(body) != "Hikvision DS-7216HUHI-K2 Web UI" {
		t.Fatalf("unexpected proxy response: %d %q", resp.StatusCode, string(body))
	}
	if resp.Header.Get("X-DVR-Path") != "/doc/page/login.asp" {
		t.Fatalf("path header mismatch: %q", resp.Header.Get("X-DVR-Path"))
	}
	if wp.Requests() != 1 {
		t.Fatalf("expected 1 proxied request, got %d", wp.Requests())
	}
}
