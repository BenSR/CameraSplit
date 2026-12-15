package config

import (
	"crypto/sha1"
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"gopkg.in/yaml.v3"
)

const (
	DefaultModel        = "DS-7216HUHI-K2"
	DefaultChannelCount = 16
	MaxChannels         = 256
	DefaultWebListen    = ":8090"

	NetworkModeMultiPort = "multiport"
	NetworkModeMacVLAN   = "macvlan"
	NetworkModeStaticIPs = "static_ips"

	AuthModeValidate    = "validate"
	AuthModePassthrough = "passthrough"
	AuthModeNone        = "none"

	RTSPModePassthrough = "passthrough"
	RTSPModeRewrite     = "rewrite"
)

var macRegex = regexp.MustCompile(`^([0-9A-Fa-f]{2}:){5}[0-9A-Fa-f]{2}$`)

// Config is the root configuration for CameraSplit.
type Config struct {
	DVR      DVRConfig       `yaml:"dvr" json:"dvr"`
	Network  NetworkConfig   `yaml:"network" json:"network"`
	ONVIF    ONVIFConfig     `yaml:"onvif" json:"onvif"`
	RTSP     RTSPProxyConfig `yaml:"rtsp" json:"rtsp"`
	Snapshot SnapshotConfig  `yaml:"snapshot" json:"snapshot"`
	Web      WebConfig       `yaml:"web" json:"web"`
	Channels []ChannelConfig `yaml:"channels" json:"channels"`
}

// DVRConfig holds connection settings for the Hikvision DVR (e.g. DS-7216HUHI-K2).
type DVRConfig struct {
	Model        string `yaml:"model" json:"model"`
	Host         string `yaml:"host" json:"host"`
	RTSPPort     int    `yaml:"rtsp_port" json:"rtsp_port"`
	HTTPPort     int    `yaml:"http_port" json:"http_port"`
	Username     string `yaml:"username" json:"username"`
	Password     string `yaml:"password" json:"password"`
	MotionEvents bool   `yaml:"motion_events" json:"motion_events"`
}

// NetworkConfig defines how virtual ONVIF cameras are exposed on the LAN
// and optionally configures a dedicated physical NIC / VLAN for the Hikvision DVR.
type NetworkConfig struct {
	Mode        string        `yaml:"mode" json:"mode"`
	Interface   string        `yaml:"interface" json:"interface"`
	VLANID      int           `yaml:"vlan_id,omitempty" json:"vlan_id,omitempty"`
	AdvertiseIP string        `yaml:"advertise_ip" json:"advertise_ip"`
	WSDiscovery bool          `yaml:"ws_discovery" json:"ws_discovery"`
	MacVLAN     MacVLANConfig `yaml:"macvlan,omitempty" json:"macvlan,omitempty"`
	DVRPort     DVRPortConfig `yaml:"dvr_port,omitempty" json:"dvr_port,omitempty"`
}

// DVRPortConfig dedicates one physical NIC (and optional 802.1Q VLAN) on a multi-NIC server
// as an isolated proxy port directly connected to the Hikvision DVR.
type DVRPortConfig struct {
	Enabled        bool   `yaml:"enabled" json:"enabled"`
	Interface      string `yaml:"interface,omitempty" json:"interface,omitempty"`
	VLANID         int    `yaml:"vlan_id,omitempty" json:"vlan_id,omitempty"`
	LocalCIDR      string `yaml:"local_cidr,omitempty" json:"local_cidr,omitempty"`
	HostRouteOnly  bool   `yaml:"host_route_only,omitempty" json:"host_route_only,omitempty"`
	DHCP           bool   `yaml:"dhcp,omitempty" json:"dhcp,omitempty"`
	WebProxyListen string `yaml:"web_proxy_listen,omitempty" json:"web_proxy_listen,omitempty"`
	SDKProxyListen string `yaml:"sdk_proxy_listen,omitempty" json:"sdk_proxy_listen,omitempty"`
}

// EffectiveUplinkInterface returns the uplink NIC name (with .<vlan> suffix when VLANID > 0).
func (n NetworkConfig) EffectiveUplinkInterface() string {
	iface := strings.TrimSpace(n.Interface)
	if iface == "" {
		return ""
	}
	if n.VLANID > 0 {
		return fmt.Sprintf("%s.%d", iface, n.VLANID)
	}
	return iface
}

// EffectiveDVRInterface returns the DVR proxy port NIC name (with .<vlan> suffix when VLANID > 0).
func (d DVRPortConfig) EffectiveInterface() string {
	iface := strings.TrimSpace(d.Interface)
	if iface == "" {
		return ""
	}
	if d.VLANID > 0 {
		return fmt.Sprintf("%s.%d", iface, d.VLANID)
	}
	return iface
}

// NeedsNetworkSetup returns true when Linux ip/sysctl network setup is required before serving.
func (c *Config) NeedsNetworkSetup() bool {
	return c.Network.Mode == NetworkModeMacVLAN || c.Network.VLANID > 0 || c.Network.DVRPort.Enabled
}

// MacVLANConfig configures dedicated L2 MacVLAN interfaces for each virtual camera.
type MacVLANConfig struct {
	Subnet    string `yaml:"subnet,omitempty" json:"subnet,omitempty"`
	Gateway   string `yaml:"gateway,omitempty" json:"gateway,omitempty"`
	IPStart   string `yaml:"ip_start,omitempty" json:"ip_start,omitempty"`
	AutoSetup bool   `yaml:"auto_setup,omitempty" json:"auto_setup,omitempty"`
}

// ONVIFConfig controls ONVIF SOAP server authentication and device identity defaults.
type ONVIFConfig struct {
	AuthMode         string `yaml:"auth_mode" json:"auth_mode"`
	Username         string `yaml:"username,omitempty" json:"username,omitempty"`
	Password         string `yaml:"password,omitempty" json:"password,omitempty"`
	ClockSkewSeconds int    `yaml:"clock_skew_seconds" json:"clock_skew_seconds"`
	Manufacturer     string `yaml:"manufacturer" json:"manufacturer"`
	FirmwareVersion  string `yaml:"firmware_version" json:"firmware_version"`
}

// RTSPProxyConfig configures the per-camera RTSP stream proxy.
type RTSPProxyConfig struct {
	Mode               string `yaml:"mode" json:"mode"`
	DialTimeoutSeconds int    `yaml:"dial_timeout_seconds" json:"dial_timeout_seconds"`
}

// SnapshotConfig configures snapshot caching and timeouts.
type SnapshotConfig struct {
	CacheSeconds   int `yaml:"cache_seconds" json:"cache_seconds"`
	TimeoutSeconds int `yaml:"timeout_seconds" json:"timeout_seconds"`
}

// WebConfig configures the embedded management dashboard.
type WebConfig struct {
	Enabled bool   `yaml:"enabled" json:"enabled"`
	Listen  string `yaml:"listen" json:"listen"`
}

// ChannelConfig represents one virtual ONVIF camera mapped to a DVR channel.
type ChannelConfig struct {
	ID         int                  `yaml:"id" json:"id"`
	Enabled    bool                 `yaml:"enabled" json:"enabled"`
	Name       string               `yaml:"name" json:"name"`
	MAC        string               `yaml:"mac" json:"mac"`
	UUID       string               `yaml:"uuid" json:"uuid"`
	BindIP     string               `yaml:"bind_ip,omitempty" json:"bind_ip,omitempty"`
	ONVIFPort  int                  `yaml:"onvif_port" json:"onvif_port"`
	RTSPPort   int                  `yaml:"rtsp_port" json:"rtsp_port"`
	MainStream StreamProfileConfig  `yaml:"main_stream" json:"main_stream"`
	SubStream  *StreamProfileConfig `yaml:"sub_stream,omitempty" json:"sub_stream,omitempty"`
}

// StreamProfileConfig describes a single RTSP video profile (HQ main or LQ sub).
type StreamProfileConfig struct {
	RTSPPath     string `yaml:"rtsp_path" json:"rtsp_path"`
	SnapshotPath string `yaml:"snapshot_path,omitempty" json:"snapshot_path,omitempty"`
	Width        int    `yaml:"width" json:"width"`
	Height       int    `yaml:"height" json:"height"`
	FPS          int    `yaml:"fps" json:"fps"`
	Bitrate      int    `yaml:"bitrate" json:"bitrate"`
	Quality      int    `yaml:"quality" json:"quality"`
	Codec        string `yaml:"codec" json:"codec"`
	Audio        bool   `yaml:"audio" json:"audio"`
}

// DefaultDS7216Config returns a ready-to-use 16-channel configuration tailored for a Hikvision DS-7216HUHI-K2.
func DefaultDS7216Config(dvrHost, username, password string, channelCount int) *Config {
	if dvrHost == "" {
		dvrHost = "192.168.1.64"
	}
	if username == "" {
		username = "admin"
	}
	if channelCount <= 0 {
		channelCount = DefaultChannelCount
	}

	cfg := &Config{
		DVR: DVRConfig{
			Model:        DefaultModel,
			Host:         dvrHost,
			RTSPPort:     554,
			HTTPPort:     80,
			Username:     username,
			Password:     password,
			MotionEvents: true,
		},
		Network: NetworkConfig{
			Mode:        NetworkModeMultiPort,
			Interface:   "",
			AdvertiseIP: "",
			WSDiscovery: true,
		},
		ONVIF: ONVIFConfig{
			AuthMode:         AuthModeValidate,
			ClockSkewSeconds: 300,
			Manufacturer:     "Hikvision",
			FirmwareVersion:  "V4.30.210",
		},
		RTSP: RTSPProxyConfig{
			Mode:               RTSPModePassthrough,
			DialTimeoutSeconds: 10,
		},
		Snapshot: SnapshotConfig{
			CacheSeconds:   2,
			TimeoutSeconds: 5,
		},
		Web: WebConfig{
			Enabled: true,
			Listen:  DefaultWebListen,
		},
		Channels: make([]ChannelConfig, 0, channelCount),
	}

	for ch := 1; ch <= channelCount; ch++ {
		cfg.Channels = append(cfg.Channels, DefaultHikvisionChannel(ch, NetworkModeMultiPort))
	}
	cfg.ApplyDefaults()
	return cfg
}

// DefaultHikvisionChannel builds the standard Hikvision DS-7216HUHI-K2 channel mapping (ch01 main / ch02 sub).
func DefaultHikvisionChannel(channelID int, networkMode string) ChannelConfig {
	onvifPort := 8000 + channelID
	rtspPort := 8554 + channelID
	if networkMode == NetworkModeMacVLAN || networkMode == NetworkModeStaticIPs {
		onvifPort = 8000
		rtspPort = 8554
	}
	mac := GenerateDeterministicMAC(channelID)
	return ChannelConfig{
		ID:        channelID,
		Enabled:   true,
		Name:      fmt.Sprintf("Camera %02d", channelID),
		MAC:       mac,
		UUID:      GenerateDeterministicUUID(DefaultModel, channelID, mac),
		ONVIFPort: onvifPort,
		RTSPPort:  rtspPort,
		MainStream: StreamProfileConfig{
			RTSPPath:     fmt.Sprintf("/Streaming/Channels/%d01", channelID),
			SnapshotPath: fmt.Sprintf("/ISAPI/Streaming/channels/%d01/picture", channelID),
			Width:        1920,
			Height:       1080,
			FPS:          15,
			Bitrate:      4096,
			Quality:      4,
			Codec:        "H264",
			Audio:        false,
		},
		SubStream: &StreamProfileConfig{
			RTSPPath:     fmt.Sprintf("/Streaming/Channels/%d02", channelID),
			SnapshotPath: fmt.Sprintf("/ISAPI/Streaming/channels/%d02/picture", channelID),
			Width:        704,
			Height:       576,
			FPS:          15,
			Bitrate:      512,
			Quality:      1,
			Codec:        "H264",
			Audio:        false,
		},
	}
}

// GenerateDeterministicMAC produces a valid locally-administered unicast MAC address
// (bit 1 of first octet set, bit 0 clear: 02:C5:72:16:XX:YY) so UniFi Protect recognizes
// each channel as a distinct physical camera consistently across restarts.
func GenerateDeterministicMAC(channelID int) string {
	hi := (channelID >> 8) & 0xFF
	lo := channelID & 0xFF
	return fmt.Sprintf("02:C5:72:16:%02X:%02X", hi, lo)
}

// GenerateDeterministicUUID generates a stable RFC 4122 UUIDv5 from model, channelID, and MAC.
func GenerateDeterministicUUID(model string, channelID int, mac string) string {
	// Fixed namespace UUID for CameraSplit: 6ba7b810-9dad-11d1-80b4-00c04fd430c8 (DNS) salted with CameraSplit
	h := sha1.New()
	h.Write([]byte("camerasplit:onvif:v1:"))
	h.Write([]byte(strings.ToLower(strings.TrimSpace(model))))
	h.Write([]byte(":"))
	var buf [4]byte
	binary.BigEndian.PutUint32(buf[:], uint32(channelID))
	h.Write(buf[:])
	h.Write([]byte(":"))
	h.Write([]byte(strings.ToUpper(strings.TrimSpace(mac))))
	sum := h.Sum(nil)

	var u [16]byte
	copy(u[:], sum[:16])
	u[6] = (u[6] & 0x0f) | 0x50 // version 5
	u[8] = (u[8] & 0x3f) | 0x80 // RFC 4122 variant

	return fmt.Sprintf("%08x-%04x-%04x-%04x-%012x",
		binary.BigEndian.Uint32(u[0:4]),
		binary.BigEndian.Uint16(u[4:6]),
		binary.BigEndian.Uint16(u[6:8]),
		binary.BigEndian.Uint16(u[8:10]),
		u[10:16],
	)
}

// Load reads and validates a YAML configuration file, applying defaults and environment overrides.
func Load(path string) (*Config, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("reading config %s: %w", path, err)
	}
	expanded := expandEnvVars(string(raw))
	var cfg Config
	if err := yaml.Unmarshal([]byte(expanded), &cfg); err != nil {
		return nil, fmt.Errorf("parsing YAML config %s: %w", path, err)
	}
	cfg.ApplyEnvOverrides()
	cfg.ApplyDefaults()
	if err := cfg.Validate(); err != nil {
		return nil, fmt.Errorf("invalid configuration: %w", err)
	}
	return &cfg, nil
}

// Save writes the configuration to disk atomically (with 0600 permissions since it may hold DVR credentials).
func Save(path string, cfg *Config) error {
	if err := cfg.Validate(); err != nil {
		return fmt.Errorf("cannot save invalid config: %w", err)
	}
	data, err := yaml.Marshal(cfg)
	if err != nil {
		return fmt.Errorf("marshaling config: %w", err)
	}
	dir := filepath.Dir(path)
	if dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return fmt.Errorf("creating config directory: %w", err)
		}
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return fmt.Errorf("writing temp config: %w", err)
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("committing config file: %w", err)
	}
	return nil
}

// ApplyEnvOverrides applies CAMERASPLIT_* environment variables for container-friendly overrides.
func (c *Config) ApplyEnvOverrides() {
	if v := os.Getenv("CAMERASPLIT_DVR_HOST"); v != "" {
		c.DVR.Host = v
	}
	if v := os.Getenv("CAMERASPLIT_DVR_USERNAME"); v != "" {
		c.DVR.Username = v
	}
	if v := os.Getenv("CAMERASPLIT_DVR_PASSWORD"); v != "" {
		c.DVR.Password = v
	}
	if v := os.Getenv("CAMERASPLIT_ONVIF_USERNAME"); v != "" {
		c.ONVIF.Username = v
	}
	if v := os.Getenv("CAMERASPLIT_ONVIF_PASSWORD"); v != "" {
		c.ONVIF.Password = v
	}
	if v := os.Getenv("CAMERASPLIT_ADVERTISE_IP"); v != "" {
		c.Network.AdvertiseIP = v
	}
	if v := os.Getenv("CAMERASPLIT_WEB_LISTEN"); v != "" {
		c.Web.Listen = v
	}
}

// ApplyDefaults populates missing fields with sensible DS-7216HUHI-K2 & UniFi Protect defaults.
func (c *Config) ApplyDefaults() {
	if c.DVR.Model == "" {
		c.DVR.Model = DefaultModel
	}
	if c.DVR.RTSPPort == 0 {
		c.DVR.RTSPPort = 554
	}
	if c.DVR.HTTPPort == 0 {
		c.DVR.HTTPPort = 80
	}
	if c.DVR.Username == "" {
		c.DVR.Username = "admin"
	}
	if c.Network.Mode == "" {
		c.Network.Mode = NetworkModeMultiPort
	}
	if c.ONVIF.AuthMode == "" {
		c.ONVIF.AuthMode = AuthModeValidate
	}
	if c.ONVIF.ClockSkewSeconds <= 0 {
		c.ONVIF.ClockSkewSeconds = 300
	}
	if c.ONVIF.Manufacturer == "" {
		c.ONVIF.Manufacturer = "Hikvision"
	}
	if c.ONVIF.FirmwareVersion == "" {
		c.ONVIF.FirmwareVersion = "V4.30.210"
	}
	if c.RTSP.Mode == "" {
		c.RTSP.Mode = RTSPModePassthrough
	}
	if c.RTSP.DialTimeoutSeconds <= 0 {
		c.RTSP.DialTimeoutSeconds = 10
	}
	if c.Snapshot.CacheSeconds < 0 {
		c.Snapshot.CacheSeconds = 0
	}
	if c.Snapshot.TimeoutSeconds <= 0 {
		c.Snapshot.TimeoutSeconds = 5
	}
	if c.Web.Listen == "" {
		c.Web.Listen = DefaultWebListen
	}
	if c.Network.DVRPort.Enabled && strings.TrimSpace(c.Network.DVRPort.LocalCIDR) == "" {
		c.Network.DVRPort.LocalCIDR = "10.72.16.1/24"
	}

	// Auto-populate sequential MacVLAN IPs if ip_start is given and bind_ip is empty.
	var baseIP net.IP
	if c.Network.Mode == NetworkModeMacVLAN && c.Network.MacVLAN.IPStart != "" {
		baseIP = net.ParseIP(c.Network.MacVLAN.IPStart).To4()
	}

	for i := range c.Channels {
		ch := &c.Channels[i]
		if ch.ID == 0 {
			ch.ID = i + 1
		}
		if ch.Name == "" {
			ch.Name = fmt.Sprintf("Camera %02d", ch.ID)
		}
		if ch.MAC == "" {
			ch.MAC = GenerateDeterministicMAC(ch.ID)
		} else {
			ch.MAC = strings.ToUpper(strings.TrimSpace(ch.MAC))
		}
		if ch.UUID == "" {
			ch.UUID = GenerateDeterministicUUID(c.DVR.Model, ch.ID, ch.MAC)
		}
		if ch.BindIP == "" && baseIP != nil {
			ip := make(net.IP, 4)
			copy(ip, baseIP)
			val := binary.BigEndian.Uint32(ip) + uint32(i)
			binary.BigEndian.PutUint32(ip, val)
			ch.BindIP = ip.String()
		}
		if ch.ONVIFPort == 0 {
			if c.Network.Mode == NetworkModeMultiPort {
				ch.ONVIFPort = 8000 + ch.ID
			} else {
				ch.ONVIFPort = 8000
			}
		}
		if ch.RTSPPort == 0 {
			if c.Network.Mode == NetworkModeMultiPort {
				ch.RTSPPort = 8554 + ch.ID
			} else {
				ch.RTSPPort = 8554
			}
		}
		applyStreamDefaults(&ch.MainStream, ch.ID, true)
		if ch.SubStream != nil {
			applyStreamDefaults(ch.SubStream, ch.ID, false)
		}
	}
}

func applyStreamDefaults(s *StreamProfileConfig, chID int, isMain bool) {
	streamNum := 1
	if !isMain {
		streamNum = 2
	}
	if s.RTSPPath == "" {
		s.RTSPPath = fmt.Sprintf("/Streaming/Channels/%d0%d", chID, streamNum)
	}
	if !strings.HasPrefix(s.RTSPPath, "/") {
		s.RTSPPath = "/" + s.RTSPPath
	}
	if s.SnapshotPath == "" {
		s.SnapshotPath = fmt.Sprintf("/ISAPI/Streaming/channels/%d0%d/picture", chID, streamNum)
	}
	if !strings.HasPrefix(s.SnapshotPath, "/") {
		s.SnapshotPath = "/" + s.SnapshotPath
	}
	if s.Width <= 0 {
		if isMain {
			s.Width = 1920
		} else {
			s.Width = 704
		}
	}
	if s.Height <= 0 {
		if isMain {
			s.Height = 1080
		} else {
			s.Height = 576
		}
	}
	if s.FPS <= 0 {
		s.FPS = 15
	}
	if s.Bitrate <= 0 {
		if isMain {
			s.Bitrate = 4096
		} else {
			s.Bitrate = 512
		}
	}
	if s.Quality <= 0 {
		if isMain {
			s.Quality = 4
		} else {
			s.Quality = 1
		}
	}
	if s.Codec == "" {
		s.Codec = "H264"
	}
}

// EffectiveONVIFCredentials returns the username/password used by virtual ONVIF servers.
func (c *Config) EffectiveONVIFCredentials() (string, string) {
	user := c.ONVIF.Username
	if user == "" {
		user = c.DVR.Username
	}
	pass := c.ONVIF.Password
	if pass == "" {
		pass = c.DVR.Password
	}
	return user, pass
}

// Validate checks for structural, port, MAC, UUID, and networking conflicts.
func (c *Config) Validate() error {
	if strings.TrimSpace(c.DVR.Host) == "" {
		return errors.New("dvr.host is required")
	}
	if c.DVR.RTSPPort < 1 || c.DVR.RTSPPort > 65535 {
		return fmt.Errorf("dvr.rtsp_port out of range: %d", c.DVR.RTSPPort)
	}
	if c.DVR.HTTPPort < 1 || c.DVR.HTTPPort > 65535 {
		return fmt.Errorf("dvr.http_port out of range: %d", c.DVR.HTTPPort)
	}

	switch c.Network.Mode {
	case NetworkModeMultiPort, NetworkModeMacVLAN, NetworkModeStaticIPs:
	default:
		return fmt.Errorf("unsupported network.mode %q (expected multiport, macvlan, or static_ips)", c.Network.Mode)
	}

	if c.Network.VLANID < 0 || c.Network.VLANID > 4094 {
		return fmt.Errorf("network.vlan_id %d out of range (0 or 1..4094)", c.Network.VLANID)
	}
	if c.Network.VLANID > 0 && strings.TrimSpace(c.Network.Interface) == "" {
		return errors.New("network.interface is required when network.vlan_id is set")
	}

	if c.Network.DVRPort.Enabled {
		dp := c.Network.DVRPort
		if strings.TrimSpace(dp.Interface) == "" {
			return errors.New("network.dvr_port.interface is required when dvr_port is enabled")
		}
		if dp.VLANID < 0 || dp.VLANID > 4094 {
			return fmt.Errorf("network.dvr_port.vlan_id %d out of range (0 or 1..4094)", dp.VLANID)
		}
		if c.Network.Interface != "" && dp.EffectiveInterface() == c.Network.EffectiveUplinkInterface() {
			return fmt.Errorf("dvr_port interface %q cannot be identical to uplink interface %q (use a separate physical NIC or a different VLAN ID)",
				dp.EffectiveInterface(), c.Network.EffectiveUplinkInterface())
		}
		localIP, localNet, err := net.ParseCIDR(strings.TrimSpace(dp.LocalCIDR))
		if err != nil || localIP.To4() == nil {
			return fmt.Errorf("network.dvr_port.local_cidr %q must be a valid IPv4 CIDR (e.g. 10.72.16.1/24)", dp.LocalCIDR)
		}
		if dp.DHCP {
			dvrIP := net.ParseIP(strings.TrimSpace(c.DVR.Host)).To4()
			if dvrIP == nil {
				return fmt.Errorf("dvr.host %q must be an IPv4 address when dvr_port.dhcp is enabled", c.DVR.Host)
			}
			if !localNet.Contains(dvrIP) {
				return fmt.Errorf("dvr.host %s is outside dvr_port.local_cidr subnet %s", dvrIP.String(), localNet.String())
			}
			if dvrIP.Equal(localIP.To4()) {
				return fmt.Errorf("dvr.host %s cannot equal dvr_port.local_cidr IP %s", dvrIP.String(), localIP.To4().String())
			}
		}
	}

	switch c.ONVIF.AuthMode {
	case AuthModeValidate, AuthModePassthrough, AuthModeNone:
	default:
		return fmt.Errorf("unsupported onvif.auth_mode %q (expected validate, passthrough, or none)", c.ONVIF.AuthMode)
	}

	switch c.RTSP.Mode {
	case RTSPModePassthrough, RTSPModeRewrite:
	default:
		return fmt.Errorf("unsupported rtsp.mode %q (expected passthrough or rewrite)", c.RTSP.Mode)
	}

	if len(c.Channels) == 0 {
		return errors.New("at least one channel must be configured")
	}

	seenIDs := make(map[int]bool)
	seenMACs := make(map[string]bool)
	seenUUIDs := make(map[string]bool)
	seenEndpoints := make(map[string]int)

	var macvlanNet *net.IPNet
	if c.Network.Mode == NetworkModeMacVLAN && strings.TrimSpace(c.Network.MacVLAN.Subnet) != "" {
		_, parsedNet, err := net.ParseCIDR(strings.TrimSpace(c.Network.MacVLAN.Subnet))
		if err != nil {
			return fmt.Errorf("invalid network.macvlan.subnet %q: %w", c.Network.MacVLAN.Subnet, err)
		}
		macvlanNet = parsedNet
	}

	for _, ch := range c.Channels {
		if ch.ID < 1 || ch.ID > MaxChannels {
			return fmt.Errorf("channel id %d out of valid range 1..%d", ch.ID, MaxChannels)
		}
		if seenIDs[ch.ID] {
			return fmt.Errorf("duplicate channel id %d", ch.ID)
		}
		seenIDs[ch.ID] = true

		if !macRegex.MatchString(ch.MAC) {
			return fmt.Errorf("channel %d has invalid MAC address %q", ch.ID, ch.MAC)
		}
		upperMAC := strings.ToUpper(ch.MAC)
		if seenMACs[upperMAC] {
			return fmt.Errorf("duplicate MAC address %s on channel %d (UniFi Protect requires a unique MAC per camera)", upperMAC, ch.ID)
		}
		seenMACs[upperMAC] = true

		if strings.TrimSpace(ch.UUID) == "" {
			return fmt.Errorf("channel %d missing uuid", ch.ID)
		}
		if seenUUIDs[ch.UUID] {
			return fmt.Errorf("duplicate UUID %s on channel %d", ch.UUID, ch.ID)
		}
		seenUUIDs[ch.UUID] = true

		if !ch.Enabled {
			continue
		}

		if ch.ONVIFPort < 1 || ch.ONVIFPort > 65535 {
			return fmt.Errorf("channel %d onvif_port %d out of range", ch.ID, ch.ONVIFPort)
		}
		if ch.RTSPPort < 1 || ch.RTSPPort > 65535 {
			return fmt.Errorf("channel %d rtsp_port %d out of range", ch.ID, ch.RTSPPort)
		}
		if ch.ONVIFPort == ch.RTSPPort {
			return fmt.Errorf("channel %d cannot use the same port (%d) for ONVIF and RTSP", ch.ID, ch.ONVIFPort)
		}

		bindKey := ch.BindIP
		if c.Network.Mode == NetworkModeMultiPort {
			bindKey = "*"
		} else {
			if bindKey == "" {
				return fmt.Errorf("channel %d requires bind_ip (or network.macvlan.ip_start) in %s mode", ch.ID, c.Network.Mode)
			}
			parsedIP := net.ParseIP(bindKey).To4()
			if parsedIP == nil {
				return fmt.Errorf("channel %d has invalid bind_ip %q", ch.ID, bindKey)
			}
			if macvlanNet != nil && !macvlanNet.Contains(parsedIP) {
				return fmt.Errorf("channel %d bind_ip %s is outside network.macvlan.subnet %s (pick an earlier ip_start or larger subnet)", ch.ID, bindKey, macvlanNet.String())
			}
		}

		onvifKey := fmt.Sprintf("%s:%d", bindKey, ch.ONVIFPort)
		if other, ok := seenEndpoints[onvifKey]; ok {
			return fmt.Errorf("ONVIF port conflict on %s between channel %d and channel %d", onvifKey, other, ch.ID)
		}
		seenEndpoints[onvifKey] = ch.ID

		rtspKey := fmt.Sprintf("%s:%d", bindKey, ch.RTSPPort)
		if other, ok := seenEndpoints[rtspKey]; ok {
			return fmt.Errorf("RTSP port conflict on %s between channel %d and channel %d", rtspKey, other, ch.ID)
		}
		seenEndpoints[rtspKey] = ch.ID
	}

	return nil
}

// DetectPrimaryIP discovers the host's primary outbound IPv4 address (no packets are actually sent).
func DetectPrimaryIP() string {
	conn, err := net.Dial("udp4", "8.8.8.8:80")
	if err == nil {
		defer conn.Close()
		if addr, ok := conn.LocalAddr().(*net.UDPAddr); ok && addr.IP != nil {
			return addr.IP.String()
		}
	}
	ifaces, err := net.Interfaces()
	if err != nil {
		return "127.0.0.1"
	}
	for _, iface := range ifaces {
		if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagLoopback != 0 {
			continue
		}
		addrs, err := iface.Addrs()
		if err != nil {
			continue
		}
		for _, a := range addrs {
			if ipNet, ok := a.(*net.IPNet); ok {
				if v4 := ipNet.IP.To4(); v4 != nil {
					return v4.String()
				}
			}
		}
	}
	return "127.0.0.1"
}

// expandEnvVars expands ${VAR} references while leaving plain strings untouched.
func expandEnvVars(input string) string {
	re := regexp.MustCompile(`\$\{([A-Za-z_][A-Za-z0-9_]*)\}`)
	return re.ReplaceAllStringFunc(input, func(match string) string {
		name := match[2 : len(match)-1]
		if val, ok := os.LookupEnv(name); ok {
			return val
		}
		return match
	})
}

// AdvertiseIPForChannel returns the IP that should be embedded in ONVIF XAddrs, StreamURI, and SnapshotURI.
func (c *Config) AdvertiseIPForChannel(ch ChannelConfig) string {
	if ch.BindIP != "" {
		return ch.BindIP
	}
	if c.Network.AdvertiseIP != "" {
		return c.Network.AdvertiseIP
	}
	return DetectPrimaryIP()
}

// ListenIPForChannel returns the IP address to pass to net.Listen.
func (c *Config) ListenIPForChannel(ch ChannelConfig) string {
	if ch.BindIP != "" {
		return ch.BindIP
	}
	return "0.0.0.0"
}
