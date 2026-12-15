package onvif

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"log/slog"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
)

const (
	wsDiscoveryMulticastAddr = "239.255.255.250:3702"
)

// WSDiscoveryResponder listens for ONVIF WS-Discovery UDP multicast probes on 239.255.255.250:3702
// and replies with per-camera ProbeMatch datagrams (and sends Hello/Bye announcements).
type WSDiscoveryResponder struct {
	mu           sync.RWMutex
	identities   []CameraIdentity
	ifaceName    string
	logger       *slog.Logger
	conn         *net.UDPConn
	probesSeen   atomic.Int64
	repliesSent  atomic.Int64
	cancel       context.CancelFunc
	wg           sync.WaitGroup
}

// NewWSDiscoveryResponder constructs a WS-Discovery responder for a list of virtual ONVIF cameras.
func NewWSDiscoveryResponder(ifaceName string, identities []CameraIdentity, logger *slog.Logger) *WSDiscoveryResponder {
	if logger == nil {
		logger = slog.Default()
	}
	copied := make([]CameraIdentity, len(identities))
	copy(copied, identities)
	return &WSDiscoveryResponder{
		identities: copied,
		ifaceName:  ifaceName,
		logger:     logger.With("component", "ws-discovery"),
	}
}

// UpdateIdentities swaps the advertised camera list cleanly without restarting the UDP socket.
func (w *WSDiscoveryResponder) UpdateIdentities(identities []CameraIdentity) {
	w.mu.Lock()
	copied := make([]CameraIdentity, len(identities))
	copy(copied, identities)
	w.identities = copied
	w.mu.Unlock()
}

// Stats returns counts of received probes and sent ProbeMatch responses.
func (w *WSDiscoveryResponder) Stats() (probes, replies int64) {
	return w.probesSeen.Load(), w.repliesSent.Load()
}

// Start opens the multicast UDP listener and announces all virtual cameras via Hello packets.
func (w *WSDiscoveryResponder) Start(parentCtx context.Context) error {
	addr, err := net.ResolveUDPAddr("udp4", wsDiscoveryMulticastAddr)
	if err != nil {
		return err
	}

	var iface *net.Interface
	if w.ifaceName != "" {
		if i, err := net.InterfaceByName(w.ifaceName); err == nil {
			iface = i
		}
	}

	conn, err := listenMulticastReusable(addr, iface)
	if err != nil {
		// Fallback to default interface if specific interface join fails.
		conn, err = net.ListenMulticastUDP("udp4", iface, addr)
		if err != nil {
			return fmt.Errorf("binding WS-Discovery UDP %s: %w", wsDiscoveryMulticastAddr, err)
		}
	}
	_ = conn.SetReadBuffer(256 << 10)
	w.conn = conn

	ctx, cancel := context.WithCancel(parentCtx)
	w.cancel = cancel

	w.sendHelloAll()

	w.wg.Add(1)
	go func() {
		defer w.wg.Done()
		w.readLoop(ctx)
	}()

	go func() {
		<-ctx.Done()
		_ = conn.Close()
	}()

	return nil
}

// Stop sends Bye notifications and closes the UDP multicast socket.
func (w *WSDiscoveryResponder) Stop() {
	if w.conn != nil {
		w.sendByeAll()
	}
	if w.cancel != nil {
		w.cancel()
	}
	if w.conn != nil {
		_ = w.conn.Close()
	}
	w.wg.Wait()
}

func (w *WSDiscoveryResponder) readLoop(ctx context.Context) {
	buf := make([]byte, 8192)
	for {
		n, src, err := w.conn.ReadFromUDP(buf)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			continue
		}
		payload := string(buf[:n])
		if !isONVIFProbe(payload) {
			continue
		}
		w.probesSeen.Add(1)
		msgID := extractXMLTagValue(payload, "MessageID")
		w.replyToProbe(src, msgID)
	}
}

func (w *WSDiscoveryResponder) replyToProbe(dst *net.UDPAddr, relatesTo string) {
	w.mu.RLock()
	cams := make([]CameraIdentity, len(w.identities))
	copy(cams, w.identities)
	w.mu.RUnlock()

	for _, cam := range cams {
		msg := BuildProbeMatch(cam, relatesTo)
		if err := w.sendFromCamera(cam, dst, msg); err != nil {
			w.logger.Debug("WS-Discovery reply failed", "camera", cam.Channel.Name, "dst", dst, "error", err)
			continue
		}
		w.repliesSent.Add(1)
	}
}

func (w *WSDiscoveryResponder) sendHelloAll() {
	mcastDst, err := net.ResolveUDPAddr("udp4", wsDiscoveryMulticastAddr)
	if err != nil {
		return
	}
	w.mu.RLock()
	cams := make([]CameraIdentity, len(w.identities))
	copy(cams, w.identities)
	w.mu.RUnlock()

	for _, cam := range cams {
		_ = w.sendFromCamera(cam, mcastDst, BuildHello(cam))
	}
}

func (w *WSDiscoveryResponder) sendByeAll() {
	mcastDst, err := net.ResolveUDPAddr("udp4", wsDiscoveryMulticastAddr)
	if err != nil {
		return
	}
	w.mu.RLock()
	cams := make([]CameraIdentity, len(w.identities))
	copy(cams, w.identities)
	w.mu.RUnlock()

	for _, cam := range cams {
		_ = w.sendFromCamera(cam, mcastDst, BuildBye(cam))
	}
}

// sendFromCamera sends a UDP datagram sourced from cam.Channel.BindIP when configured
// (ensuring MacVLAN / dedicated-IP cameras reply from their own IP & MAC on the camera VLAN
// and never leak multicast Hello/Bye announcements onto a separate Management DHCP NIC).
func (w *WSDiscoveryResponder) sendFromCamera(cam CameraIdentity, dst *net.UDPAddr, payload []byte) error {
	if cam.Channel.BindIP != "" {
		bindIP := net.ParseIP(cam.Channel.BindIP).To4()
		if bindIP != nil {
			laddr := &net.UDPAddr{IP: bindIP, Port: 0}
			c, err := net.DialUDP("udp4", laddr, dst)
			if err == nil {
				defer c.Close()
				if dst.IP != nil && dst.IP.IsMulticast() {
					if raw, rerr := c.SyscallConn(); rerr == nil {
						var mreqn syscall.IPMreqn
						copy(mreqn.Address[:], bindIP)
						_ = raw.Control(func(fd uintptr) {
							_ = syscall.SetsockoptIPMreqn(int(fd), syscall.IPPROTO_IP, syscall.IP_MULTICAST_IF, &mreqn)
						})
					}
				}
				_, err = c.Write(payload)
				return err
			}
		}
	}
	if w.conn != nil {
		_, err := w.conn.WriteToUDP(payload, dst)
		return err
	}
	return nil
}

func isONVIFProbe(payload string) bool {
	if !strings.Contains(payload, "Probe") || strings.Contains(payload, "ProbeMatches") {
		return false
	}
	low := strings.ToLower(payload)
	// Match ONVIF NetworkVideoTransmitter, Device, or wildcard Probes (no Types restriction)
	if strings.Contains(low, "networkvideotransmitter") || strings.Contains(low, "device") {
		return true
	}
	return !strings.Contains(low, ":types") && !strings.Contains(low, "<types")
}

func extractXMLTagValue(xmlStr, localTag string) string {
	// Fast scan for <...MessageID...>value</...MessageID>
	idx := strings.Index(xmlStr, localTag)
	if idx < 0 {
		return ""
	}
	gt := strings.IndexByte(xmlStr[idx:], '>')
	if gt < 0 {
		return ""
	}
	start := idx + gt + 1
	end := strings.IndexByte(xmlStr[start:], '<')
	if end < 0 {
		return ""
	}
	return strings.TrimSpace(xmlStr[start : start+end])
}

func randomMessageUUID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	h := hex.EncodeToString(b[:])
	return fmt.Sprintf("urn:uuid:%s-%s-%s-%s-%s", h[0:8], h[8:12], h[12:16], h[16:20], h[20:32])
}

// BuildProbeMatch constructs a compact (<1200 bytes) WS-Discovery ProbeMatches SOAP packet for one camera.
func BuildProbeMatch(id CameraIdentity, relatesTo string) []byte {
	relTag := ""
	if relatesTo != "" {
		relTag = fmt.Sprintf(`<a:RelatesTo>%s</a:RelatesTo>`, xmlEsc(relatesTo))
	}
	xmlStr := fmt.Sprintf(
		`<?xml version="1.0" encoding="UTF-8"?>`+
			`<s:Envelope xmlns:s="http://www.w3.org/2003/05/soap-envelope" `+
			`xmlns:a="http://schemas.xmlsoap.org/ws/2004/08/addressing" `+
			`xmlns:d="http://schemas.xmlsoap.org/ws/2005/04/discovery" `+
			`xmlns:dn="http://www.onvif.org/ver10/network/wsdl">`+
			`<s:Header>`+
			`<a:MessageID>%s</a:MessageID>%s`+
			`<a:To>http://schemas.xmlsoap.org/ws/2004/08/addressing/role/anonymous</a:To>`+
			`<a:Action>http://schemas.xmlsoap.org/ws/2005/04/discovery/ProbeMatches</a:Action>`+
			`</s:Header>`+
			`<s:Body><d:ProbeMatches><d:ProbeMatch>`+
			`<a:EndpointReference><a:Address>urn:uuid:%s</a:Address></a:EndpointReference>`+
			`<d:Types>dn:NetworkVideoTransmitter</d:Types>`+
			`<d:Scopes>%s</d:Scopes>`+
			`<d:XAddrs>%s</d:XAddrs>`+
			`<d:MetadataVersion>1</d:MetadataVersion>`+
			`</d:ProbeMatch></d:ProbeMatches></s:Body></s:Envelope>`,
		randomMessageUUID(),
		relTag,
		xmlEsc(id.Channel.UUID),
		xmlEsc(strings.Join(id.scopes(), " ")),
		xmlEsc(id.deviceServiceURL()),
	)
	return []byte(xmlStr)
}

// BuildHello constructs a WS-Discovery Hello announcement for one virtual camera.
func BuildHello(id CameraIdentity) []byte {
	xmlStr := fmt.Sprintf(
		`<?xml version="1.0" encoding="UTF-8"?>`+
			`<s:Envelope xmlns:s="http://www.w3.org/2003/05/soap-envelope" `+
			`xmlns:wsa="http://schemas.xmlsoap.org/ws/2004/08/addressing" `+
			`xmlns:d="http://schemas.xmlsoap.org/ws/2005/04/discovery" `+
			`xmlns:dn="http://www.onvif.org/ver10/network/wsdl" `+
			`xmlns:tds="http://www.onvif.org/ver10/device/wsdl">`+
			`<s:Header>`+
			`<wsa:MessageID>%s</wsa:MessageID>`+
			`<wsa:To>urn:schemas-xmlsoap-org:ws:2005:04:discovery</wsa:To>`+
			`<wsa:Action>http://schemas.xmlsoap.org/ws/2005/04/discovery/Hello</wsa:Action>`+
			`</s:Header>`+
			`<s:Body><d:Hello>`+
			`<wsa:EndpointReference><wsa:Address>urn:uuid:%s</wsa:Address></wsa:EndpointReference>`+
			`<d:Types>dn:NetworkVideoTransmitter tds:Device</d:Types>`+
			`<d:Scopes>%s</d:Scopes>`+
			`<d:XAddrs>%s</d:XAddrs>`+
			`<d:MetadataVersion>1</d:MetadataVersion>`+
			`</d:Hello></s:Body></s:Envelope>`,
		randomMessageUUID(),
		xmlEsc(id.Channel.UUID),
		xmlEsc(strings.Join(id.scopes(), " ")),
		xmlEsc(id.deviceServiceURL()),
	)
	return []byte(xmlStr)
}

// BuildBye constructs a WS-Discovery Bye packet sent on graceful shutdown.
func BuildBye(id CameraIdentity) []byte {
	xmlStr := fmt.Sprintf(
		`<?xml version="1.0" encoding="UTF-8"?>`+
			`<s:Envelope xmlns:s="http://www.w3.org/2003/05/soap-envelope" `+
			`xmlns:wsa="http://schemas.xmlsoap.org/ws/2004/08/addressing" `+
			`xmlns:d="http://schemas.xmlsoap.org/ws/2005/04/discovery">`+
			`<s:Header>`+
			`<wsa:MessageID>%s</wsa:MessageID>`+
			`<wsa:To>urn:schemas-xmlsoap-org:ws:2005:04:discovery</wsa:To>`+
			`<wsa:Action>http://schemas.xmlsoap.org/ws/2005/04/discovery/Bye</wsa:Action>`+
			`</s:Header>`+
			`<s:Body><d:Bye>`+
			`<wsa:EndpointReference><wsa:Address>urn:uuid:%s</wsa:Address></wsa:EndpointReference>`+
			`</d:Bye></s:Body></s:Envelope>`,
		randomMessageUUID(),
		xmlEsc(id.Channel.UUID),
	)
	return []byte(xmlStr)
}

func listenMulticastReusable(addr *net.UDPAddr, iface *net.Interface) (*net.UDPConn, error) {
	lc := net.ListenConfig{
		Control: func(network, address string, c syscall.RawConn) error {
			var sockErr error
			if err := c.Control(func(fd uintptr) {
				sockErr = syscall.SetsockoptInt(int(fd), syscall.SOL_SOCKET, syscall.SO_REUSEADDR, 1)
			}); err != nil {
				return err
			}
			return sockErr
		},
	}
	pc, err := lc.ListenPacket(context.Background(), "udp4", fmt.Sprintf("0.0.0.0:%d", addr.Port))
	if err != nil {
		return nil, err
	}
	udpConn, ok := pc.(*net.UDPConn)
	if !ok {
		_ = pc.Close()
		return nil, fmt.Errorf("unexpected packet conn type")
	}

	rawConn, err := udpConn.SyscallConn()
	if err != nil {
		_ = udpConn.Close()
		return nil, err
	}
	var mreqn syscall.IPMreqn
	copy(mreqn.Multiaddr[:], addr.IP.To4())
	if iface != nil {
		mreqn.Ifindex = int32(iface.Index)
		if addrs, err := iface.Addrs(); err == nil {
			for _, a := range addrs {
				if ipNet, ok := a.(*net.IPNet); ok {
					if v4 := ipNet.IP.To4(); v4 != nil {
						copy(mreqn.Address[:], v4)
						break
					}
				}
			}
		}
	}
	var joinErr error
	if err := rawConn.Control(func(fd uintptr) {
		joinErr = syscall.SetsockoptIPMreqn(int(fd), syscall.IPPROTO_IP, syscall.IP_ADD_MEMBERSHIP, &mreqn)
	}); err != nil {
		_ = udpConn.Close()
		return nil, err
	}
	if joinErr != nil {
		_ = udpConn.Close()
		return nil, joinErr
	}
	return udpConn, nil
}
