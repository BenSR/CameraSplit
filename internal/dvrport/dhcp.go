package dvrport

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

const (
	dhcpOpRequest = 1
	dhcpOpReply   = 2

	dhcpMsgDiscover = 1
	dhcpMsgOffer    = 2
	dhcpMsgRequest  = 3
	dhcpMsgAck      = 5
	dhcpMsgInform   = 8

	dhcpOptSubnetMask   = 1
	dhcpOptRouter       = 3
	dhcpOptDNS          = 6
	dhcpOptRequestedIP  = 50
	dhcpOptLeaseTime    = 51
	dhcpOptMessageType  = 53
	dhcpOptServerID     = 54
	dhcpOptEnd          = 255
)

var dhcpMagicCookie = []byte{99, 130, 83, 99}

// DHCPConfig configures the isolated single-port DHCPv4 server for the direct-attached Hikvision DVR.
type DHCPConfig struct {
	Interface string // Effective Linux interface (e.g. enp2s0 or enp2s0.50)
	ServerIP  net.IP // Server IP on that interface (e.g. 10.72.16.1)
	Subnet    *net.IPNet
	LeaseIP   net.IP // Fixed IP handed to the DVR (dvr.host, e.g. 10.72.16.10)
	LeaseTTL  time.Duration
}

// DHCPStats reports runtime telemetry for the isolated DVR-port DHCP server.
type DHCPStats struct {
	Running      bool      `json:"running"`
	Interface    string    `json:"interface,omitempty"`
	ServerIP     string    `json:"server_ip,omitempty"`
	LeaseIP      string    `json:"lease_ip,omitempty"`
	LeasesServed int64     `json:"leases_served"`
	LastClientMAC string   `json:"last_client_mac,omitempty"`
	LastLeaseAt  time.Time `json:"last_lease_at,omitempty"`
	LastError    string    `json:"last_error,omitempty"`
}

// DHCPServer is a minimal RFC 2131 DHCPv4 server bound strictly to the DVR NIC via SO_BINDTODEVICE
// so it can never respond to clients on the UDM/UniFi uplink NIC.
type DHCPServer struct {
	cfg    DHCPConfig
	logger *slog.Logger

	conn   *net.UDPConn
	cancel context.CancelFunc
	wg     sync.WaitGroup

	running      atomic.Bool
	leasesServed atomic.Int64

	mu            sync.RWMutex
	lastClientMAC string
	lastLeaseAt   time.Time
	lastErr       string
}

// NewDHCPServer creates an isolated DVR-port DHCPv4 server.
func NewDHCPServer(cfg DHCPConfig, logger *slog.Logger) (*DHCPServer, error) {
	if cfg.Interface == "" {
		return nil, errors.New("DHCP interface is required")
	}
	cfg.ServerIP = cfg.ServerIP.To4()
	cfg.LeaseIP = cfg.LeaseIP.To4()
	if cfg.ServerIP == nil || cfg.LeaseIP == nil || cfg.Subnet == nil {
		return nil, errors.New("DHCP requires valid IPv4 ServerIP, LeaseIP, and Subnet")
	}
	if cfg.LeaseTTL <= 0 {
		cfg.LeaseTTL = 24 * time.Hour
	}
	if logger == nil {
		logger = slog.Default()
	}
	return &DHCPServer{
		cfg:    cfg,
		logger: logger.With("component", "dvr-dhcp", "iface", cfg.Interface),
	}, nil
}

// Start binds UDP :67 strictly to cfg.Interface using SO_BINDTODEVICE and begins serving leases.
func (s *DHCPServer) Start(parentCtx context.Context) error {
	lc := net.ListenConfig{
		Control: func(network, address string, c syscall.RawConn) error {
			var sockErr error
			if err := c.Control(func(fd uintptr) {
				if err := syscall.SetsockoptInt(int(fd), syscall.SOL_SOCKET, syscall.SO_REUSEADDR, 1); err != nil {
					sockErr = err
					return
				}
				if err := syscall.SetsockoptInt(int(fd), syscall.SOL_SOCKET, syscall.SO_BROADCAST, 1); err != nil {
					sockErr = err
					return
				}
				// HARD ISOLATION: refuse to start if SO_BINDTODEVICE fails so DHCP can NEVER leak to UDM LAN.
				if err := syscall.SetsockoptString(int(fd), syscall.SOL_SOCKET, syscall.SO_BINDTODEVICE, s.cfg.Interface); err != nil {
					sockErr = fmt.Errorf("SO_BINDTODEVICE(%s) failed (requires root or CAP_NET_RAW): %w", s.cfg.Interface, err)
					return
				}
			}); err != nil {
				return err
			}
			return sockErr
		},
	}

	pc, err := lc.ListenPacket(parentCtx, "udp4", "0.0.0.0:67")
	if err != nil {
		s.setError(err)
		return err
	}
	udpConn, ok := pc.(*net.UDPConn)
	if !ok {
		_ = pc.Close()
		return errors.New("unexpected packet conn type")
	}
	s.conn = udpConn
	s.running.Store(true)
	s.setError(nil)

	ctx, cancel := context.WithCancel(parentCtx)
	s.cancel = cancel

	s.logger.Info("Isolated DVR-port DHCPv4 server active",
		"server_ip", s.cfg.ServerIP.String(),
		"lease_ip", s.cfg.LeaseIP.String(),
	)

	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		s.serveLoop(ctx)
	}()

	go func() {
		<-ctx.Done()
		_ = udpConn.Close()
	}()

	return nil
}

// Stop closes the DHCP socket and waits for the receive loop to exit.
func (s *DHCPServer) Stop() {
	if s.cancel != nil {
		s.cancel()
	}
	if s.conn != nil {
		_ = s.conn.Close()
	}
	s.wg.Wait()
	s.running.Store(false)
}

// Stats returns live DHCP status and last leased DVR MAC address.
func (s *DHCPServer) Stats() DHCPStats {
	s.mu.RLock()
	mac := s.lastClientMAC
	at := s.lastLeaseAt
	le := s.lastErr
	s.mu.RUnlock()
	return DHCPStats{
		Running:       s.running.Load(),
		Interface:     s.cfg.Interface,
		ServerIP:      s.cfg.ServerIP.String(),
		LeaseIP:       s.cfg.LeaseIP.String(),
		LeasesServed:  s.leasesServed.Load(),
		LastClientMAC: mac,
		LastLeaseAt:   at,
		LastError:     le,
	}
}

func (s *DHCPServer) setError(err error) {
	s.mu.Lock()
	if err != nil {
		s.lastErr = err.Error()
	} else {
		s.lastErr = ""
	}
	s.mu.Unlock()
}

func (s *DHCPServer) serveLoop(ctx context.Context) {
	buf := make([]byte, 1500)
	bcastDst := &net.UDPAddr{IP: net.IPv4bcast, Port: 68}
	for {
		n, _, err := s.conn.ReadFromUDP(buf)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			continue
		}
		reply, clientMAC, msgType, ok := s.HandlePacket(buf[:n])
		if !ok {
			continue
		}
		if _, err := s.conn.WriteToUDP(reply, bcastDst); err != nil {
			s.logger.Debug("DHCP reply send failed", "error", err)
			continue
		}
		if msgType == dhcpMsgAck {
			s.leasesServed.Add(1)
			s.mu.Lock()
			s.lastClientMAC = clientMAC
			s.lastLeaseAt = time.Now().UTC()
			s.mu.Unlock()
			s.logger.Info("Assigned DVR DHCP lease", "mac", clientMAC, "ip", s.cfg.LeaseIP.String())
		}
	}
}

// HandlePacket processes one raw BOOTP/DHCPv4 request packet and returns the reply bytes.
func (s *DHCPServer) HandlePacket(pkt []byte) (reply []byte, clientMAC string, replyType byte, ok bool) {
	if len(pkt) < 240 || pkt[0] != dhcpOpRequest {
		return nil, "", 0, false
	}
	if !bytes.Equal(pkt[236:240], dhcpMagicCookie) {
		return nil, "", 0, false
	}

	hlen := int(pkt[2])
	if hlen <= 0 || hlen > 16 {
		hlen = 6
	}
	mac := net.HardwareAddr(pkt[28 : 28+hlen])
	clientMAC = mac.String()

	// Parse DHCP options
	var reqMsgType byte
	opts := pkt[240:]
	for i := 0; i < len(opts); {
		code := opts[i]
		if code == dhcpOptEnd {
			break
		}
		if code == 0 { // Pad
			i++
			continue
		}
		if i+1 >= len(opts) {
			break
		}
		optLen := int(opts[i+1])
		if i+2+optLen > len(opts) {
			break
		}
		val := opts[i+2 : i+2+optLen]
		if code == dhcpOptMessageType && optLen == 1 {
			reqMsgType = val[0]
		}
		i += 2 + optLen
	}

	switch reqMsgType {
	case dhcpMsgDiscover:
		replyType = dhcpMsgOffer
	case dhcpMsgRequest, dhcpMsgInform:
		replyType = dhcpMsgAck
	default:
		return nil, clientMAC, 0, false
	}

	out := make([]byte, 300)
	out[0] = dhcpOpReply
	out[1] = pkt[1]              // htype (1 = Ethernet)
	out[2] = pkt[2]              // hlen (6)
	copy(out[4:8], pkt[4:8])     // xid
	copy(out[10:12], pkt[10:12]) // flags
	// Set broadcast flag so devices without IP stack routing yet accept the reply over direct cable.
	out[10] |= 0x80
	if reqMsgType != dhcpMsgInform {
		copy(out[16:20], s.cfg.LeaseIP) // yiaddr
	} else {
		copy(out[12:16], pkt[12:16]) // preserve ciaddr
	}
	copy(out[20:24], s.cfg.ServerIP) // siaddr
	copy(out[28:44], pkt[28:44])     // chaddr
	copy(out[236:240], dhcpMagicCookie)

	pos := 240
	appendOpt := func(code byte, data ...byte) {
		out[pos] = code
		out[pos+1] = byte(len(data))
		copy(out[pos+2:], data)
		pos += 2 + len(data)
	}

	appendOpt(dhcpOptMessageType, replyType)
	appendOpt(dhcpOptServerID, s.cfg.ServerIP...)

	mask := s.cfg.Subnet.Mask
	if len(mask) == 16 {
		mask = mask[12:16]
	}
	appendOpt(dhcpOptSubnetMask, mask...)
	appendOpt(dhcpOptRouter, s.cfg.ServerIP...)
	appendOpt(dhcpOptDNS, s.cfg.ServerIP...)

	if reqMsgType != dhcpMsgInform {
		var leaseBytes [4]byte
		binary.BigEndian.PutUint32(leaseBytes[:], uint32(s.cfg.LeaseTTL.Seconds()))
		appendOpt(dhcpOptLeaseTime, leaseBytes[:]...)
	}

	out[pos] = dhcpOptEnd
	pos++
	if pos < 300 {
		pos = 300
	}
	return out[:pos], clientMAC, replyType, true
}
