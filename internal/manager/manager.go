package manager

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/BenSR/CameraSplit/internal/config"
	"github.com/BenSR/CameraSplit/internal/dvrport"
	"github.com/BenSR/CameraSplit/internal/hikvision"
	"github.com/BenSR/CameraSplit/internal/network"
	"github.com/BenSR/CameraSplit/internal/onvif"
	"github.com/BenSR/CameraSplit/internal/rtsp"
	"github.com/BenSR/CameraSplit/internal/snapshot"
)

// CameraInstance bundles all runtime services for a single virtual ONVIF camera.
type CameraInstance struct {
	Config      config.ChannelConfig
	Identity    onvif.CameraIdentity
	ONVIF       *onvif.Server
	RTSP        *rtsp.Proxy
	Snapshot    *snapshot.Proxy
	Running     bool
	StartError  string
}

// CameraStatus is the JSON-serializable runtime view of one virtual camera.
type CameraStatus struct {
	ID            int                  `json:"id"`
	Name          string               `json:"name"`
	Enabled       bool                 `json:"enabled"`
	Running       bool                 `json:"running"`
	StartError    string               `json:"start_error,omitempty"`
	MAC           string               `json:"mac"`
	UUID          string               `json:"uuid"`
	AdvertiseIP   string               `json:"advertise_ip"`
	ONVIFPort     int                  `json:"onvif_port"`
	RTSPPort      int                  `json:"rtsp_port"`
	AdoptTarget   string               `json:"adopt_target"`
	ONVIFURL      string               `json:"onvif_url"`
	MainRTSPURL   string               `json:"main_rtsp_url"`
	SubRTSPURL    string               `json:"sub_rtsp_url,omitempty"`
	MainCodec     string               `json:"main_codec"`
	MainRes       string               `json:"main_resolution"`
	SubRes        string               `json:"sub_resolution,omitempty"`
	CodecWarning  string               `json:"codec_warning,omitempty"`
	ONVIFStats    onvif.ServerStats    `json:"onvif_stats"`
	RTSPStats     rtsp.Stats           `json:"rtsp_stats"`
	SnapshotStats snapshot.Stats       `json:"snapshot_stats"`
}

// DVRPortStatus exposes telemetry for the optional dedicated DVR proxy port NIC.
type DVRPortStatus struct {
	Enabled         bool              `json:"enabled"`
	Interface       string            `json:"interface,omitempty"`
	VLANID          int               `json:"vlan_id,omitempty"`
	LocalCIDR       string            `json:"local_cidr,omitempty"`
	HostRouteOnly   bool              `json:"host_route_only,omitempty"`
	DHCP            dvrport.DHCPStats `json:"dhcp,omitempty"`
	WebProxyURL     string            `json:"web_proxy_url,omitempty"`
	WebProxyReqs    int64             `json:"web_proxy_requests,omitempty"`
	SDKProxyAddr    string            `json:"sdk_proxy_addr,omitempty"`
}

// SystemStatus is the complete live telemetry payload returned to the Web UI and CLI.
type SystemStatus struct {
	Version           string         `json:"version"`
	StartedAt         time.Time      `json:"started_at"`
	UptimeSeconds     int64          `json:"uptime_seconds"`
	HostOS            string         `json:"host_os"`
	HostArch          string         `json:"host_arch"`
	NumCPU            int            `json:"num_cpu"`
	GoRoutines        int            `json:"goroutines"`
	MemoryAllocMB     float64        `json:"memory_alloc_mb"`
	DVRHost           string         `json:"dvr_host"`
	DVRModel          string         `json:"dvr_model"`
	NetworkMode       string         `json:"network_mode"`
	UplinkInterface   string         `json:"uplink_interface,omitempty"`
	AdvertiseIP       string         `json:"advertise_ip"`
	WSDiscoveryOn     bool           `json:"ws_discovery_enabled"`
	WSDProbesSeen     int64          `json:"ws_discovery_probes"`
	WSDRepliesSent    int64          `json:"ws_discovery_replies"`
	AlertStreamOn     bool           `json:"alert_stream_enabled"`
	AlertConnected    bool           `json:"alert_stream_connected"`
	AlertEventsTotal  int64          `json:"alert_events_total"`
	DVRPort           DVRPortStatus  `json:"dvr_port"`
	EnabledChannels   int            `json:"enabled_channels"`
	RunningChannels   int            `json:"running_channels"`
	ActiveStreams     int64          `json:"active_streams"`
	TotalBytesFromDVR int64          `json:"total_bytes_from_dvr"`
	Cameras           []CameraStatus `json:"cameras"`
}

// DiagnosticCheck represents one step of an end-to-end channel diagnostic test.
type DiagnosticCheck struct {
	Name    string `json:"name"`
	OK      bool   `json:"ok"`
	Detail  string `json:"detail"`
	Latency string `json:"latency,omitempty"`
}

// DiagnosticReport summarizes the self-test for one virtual camera channel.
type DiagnosticReport struct {
	ChannelID int               `json:"channel_id"`
	Name      string            `json:"name"`
	OverallOK bool              `json:"overall_ok"`
	Checks    []DiagnosticCheck `json:"checks"`
}

// Manager orchestrates all virtual ONVIF cameras, RTSP/snapshot proxies, WS-Discovery,
// the shared Hikvision ISAPI alertStream motion bridge, and optional dedicated DVR proxy port services.
type Manager struct {
	version    string
	configPath string
	logger     *slog.Logger
	startedAt  time.Time

	mu          sync.RWMutex
	cfg         *config.Config
	cameras     map[int]*CameraInstance
	wsd         *onvif.WSDiscoveryResponder
	alertStream *hikvision.AlertStreamListener
	dvrDHCP     *dvrport.DHCPServer
	dvrWebProxy *dvrport.WebProxy
	dvrSDKProxy *dvrport.TCPProxy
	dvrClient   *hikvision.Client
	runCtx      context.Context
	runCancel   context.CancelFunc
}

// New creates a Manager bound to the initial configuration and optional config file path.
func New(cfg *config.Config, configPath, version string, logger *slog.Logger) *Manager {
	if logger == nil {
		logger = slog.Default()
	}
	if version == "" {
		version = "dev"
	}
	return &Manager{
		version:    version,
		configPath: configPath,
		logger:     logger,
		startedAt:  time.Now().UTC(),
		cfg:        cfg,
		cameras:    make(map[int]*CameraInstance),
	}
}

// Start launches all enabled virtual cameras, WS-Discovery, and the Hikvision alertStream listener.
func (m *Manager) Start(parentCtx context.Context) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.startLocked(parentCtx)
}

func (m *Manager) startLocked(parentCtx context.Context) error {
	ctx, cancel := context.WithCancel(parentCtx)
	m.runCtx = ctx
	m.runCancel = cancel

	cfg := m.cfg
	if cfg.Network.Mode == config.NetworkModeMacVLAN && cfg.Network.MacVLAN.AutoSetup {
		if err := network.ApplySetup(cfg); err != nil {
			m.logger.Warn("Auto MacVLAN setup failed (may need sudo / CAP_NET_ADMIN)", "error", err)
		} else {
			m.logger.Info("Native Linux MacVLAN interfaces configured")
		}
	}

	snapTimeout := time.Duration(cfg.Snapshot.TimeoutSeconds) * time.Second
	m.dvrClient = hikvision.NewClient(cfg.DVR.Host, cfg.DVR.HTTPPort, cfg.DVR.RTSPPort, cfg.DVR.Username, cfg.DVR.Password, snapTimeout)

	onvifUser, onvifPass := cfg.EffectiveONVIFCredentials()
	authCfg := onvif.AuthConfig{
		Mode:             cfg.ONVIF.AuthMode,
		Username:         onvifUser,
		Password:         onvifPass,
		ClockSkewSeconds: cfg.ONVIF.ClockSkewSeconds,
	}

	upstreamRTSP := net.JoinHostPort(cfg.DVR.Host, fmt.Sprintf("%d", cfg.DVR.RTSPPort))
	cacheTTL := time.Duration(cfg.Snapshot.CacheSeconds) * time.Second
	dialTimeout := time.Duration(cfg.RTSP.DialTimeoutSeconds) * time.Second

	m.cameras = make(map[int]*CameraInstance, len(cfg.Channels))
	var wsdIdentities []onvif.CameraIdentity

	for _, ch := range cfg.Channels {
		advIP := cfg.AdvertiseIPForChannel(ch)
		listenIP := cfg.ListenIPForChannel(ch)

		id := onvif.CameraIdentity{
			Channel:         ch,
			AdvertiseIP:     advIP,
			Manufacturer:    cfg.ONVIF.Manufacturer,
			Model:           cfg.DVR.Model,
			FirmwareVersion: cfg.ONVIF.FirmwareVersion,
			SerialNumber:    fmt.Sprintf("%s-CH%02d", strings.ReplaceAll(cfg.DVR.Model, " ", ""), ch.ID),
			HardwareID:      cfg.DVR.Model,
			Username:        onvifUser,
			RTSPMode:        cfg.RTSP.Mode,
			EventsEnabled:   cfg.DVR.MotionEvents,
		}

		subSnap := ""
		subRTSP := ""
		if ch.SubStream != nil {
			subSnap = ch.SubStream.SnapshotPath
			subRTSP = ch.SubStream.RTSPPath
		}

		snapProxy := snapshot.NewProxy(ch.ID, ch.MainStream.SnapshotPath, subSnap, cacheTTL, m.dvrClient)

		rtspProxy := rtsp.NewProxy(rtsp.ProxyConfig{
			ChannelID:      ch.ID,
			ListenAddr:     net.JoinHostPort(listenIP, fmt.Sprintf("%d", ch.RTSPPort)),
			UpstreamAddr:   upstreamRTSP,
			AdvertiseHost:  advIP,
			AdvertisePort:  ch.RTSPPort,
			Mode:           cfg.RTSP.Mode,
			MainSourcePath: ch.MainStream.RTSPPath,
			SubSourcePath:  subRTSP,
			DialTimeout:    dialTimeout,
		}, m.logger)

		onvifSrv := onvif.NewServer(
			net.JoinHostPort(listenIP, fmt.Sprintf("%d", ch.ONVIFPort)),
			id,
			authCfg,
			snapProxy.Get,
			m.logger,
		)

		inst := &CameraInstance{
			Config:   ch,
			Identity: id,
			ONVIF:    onvifSrv,
			RTSP:     rtspProxy,
			Snapshot: snapProxy,
		}

		if ch.Enabled {
			if err := rtspProxy.Start(ctx); err != nil {
				inst.StartError = err.Error()
				m.logger.Error("Failed starting RTSP proxy", "channel", ch.ID, "error", err)
			} else if err := onvifSrv.Start(); err != nil {
				_ = rtspProxy.Stop()
				inst.StartError = err.Error()
				m.logger.Error("Failed starting ONVIF server", "channel", ch.ID, "error", err)
			} else {
				inst.Running = true
				wsdIdentities = append(wsdIdentities, id)
				m.logger.Info("Virtual ONVIF camera started",
					"channel", ch.ID,
					"name", ch.Name,
					"mac", ch.MAC,
					"onvif", fmt.Sprintf("http://%s:%d/onvif/device_service", advIP, ch.ONVIFPort),
					"rtsp", fmt.Sprintf("rtsp://%s:%d%s", advIP, ch.RTSPPort, ch.MainStream.RTSPPath),
				)
			}
		}

		m.cameras[ch.ID] = inst
	}

	// Start WS-Discovery multicast responder strictly on the UDM/UniFi camera network.
	// In MacVLAN mode, prefer the first active MacVLAN interface (cs_camXX) because a dedicated
	// camera traffic NIC (e.g. enp2s0) often has no host IP of its own — joining on cs_camXX
	// ensures IGMP reports carry a valid Camera VLAN source IP and never join on Management DHCP.
	if cfg.Network.WSDiscovery && len(wsdIdentities) > 0 {
		wsdIface := cfg.Network.EffectiveUplinkInterface()
		if cfg.Network.Mode == config.NetworkModeMacVLAN {
			camIface := network.InterfaceName(wsdIdentities[0].Channel.ID)
			if _, err := net.InterfaceByName(camIface); err == nil {
				wsdIface = camIface
			}
		}
		wsd := onvif.NewWSDiscoveryResponder(wsdIface, wsdIdentities, m.logger)
		if err := wsd.Start(ctx); err != nil {
			m.logger.Warn("WS-Discovery UDP 3702 listener could not bind (manual adoption in UniFi Protect still works)", "error", err)
		} else {
			m.wsd = wsd
			m.logger.Info("WS-Discovery responder active", "cameras", len(wsdIdentities), "iface", wsdIface)
		}
	}

	// Start dedicated DVR proxy port services (isolated DHCPv4 + Web UI reverse proxy + optional SDK proxy)
	if cfg.Network.DVRPort.Enabled {
		dp := cfg.Network.DVRPort
		if dp.DHCP {
			srvIP, subnet, parseErr := net.ParseCIDR(strings.TrimSpace(dp.LocalCIDR))
			leaseIP := net.ParseIP(strings.TrimSpace(cfg.DVR.Host))
			if parseErr == nil && srvIP != nil && leaseIP != nil {
				dhcpSrv, err := dvrport.NewDHCPServer(dvrport.DHCPConfig{
					Interface: dp.EffectiveInterface(),
					ServerIP:  srvIP,
					Subnet:    subnet,
					LeaseIP:   leaseIP,
				}, m.logger)
				if err != nil {
					m.logger.Warn("DVR-port DHCP configuration error", "error", err)
				} else if err := dhcpSrv.Start(ctx); err != nil {
					m.logger.Warn("Isolated DVR-port DHCP failed to start (needs root / CAP_NET_RAW)", "error", err)
					m.dvrDHCP = dhcpSrv
				} else {
					m.dvrDHCP = dhcpSrv
				}
			}
		}
		if strings.TrimSpace(dp.WebProxyListen) != "" {
			wp, err := dvrport.NewWebProxy(dp.WebProxyListen, cfg.DVR.Host, cfg.DVR.HTTPPort, m.logger)
			if err != nil {
				m.logger.Warn("DVR admin web proxy config error", "error", err)
			} else if err := wp.Start(); err != nil {
				m.logger.Warn("DVR admin web proxy failed to listen", "listen", dp.WebProxyListen, "error", err)
			} else {
				m.dvrWebProxy = wp
			}
		}
		if strings.TrimSpace(dp.SDKProxyListen) != "" {
			sp := dvrport.NewTCPProxy(dp.SDKProxyListen, net.JoinHostPort(cfg.DVR.Host, "8000"), m.logger)
			if err := sp.Start(ctx); err != nil {
				m.logger.Warn("DVR SDK TCP proxy failed to listen", "listen", dp.SDKProxyListen, "error", err)
			} else {
				m.dvrSDKProxy = sp
			}
		}
	}

	// Start shared Hikvision ISAPI alertStream motion listener
	if cfg.DVR.MotionEvents {
		al := hikvision.NewAlertStreamListener(
			cfg.DVR.Host,
			cfg.DVR.HTTPPort,
			cfg.DVR.Username,
			cfg.DVR.Password,
			m.handleMotionEvent,
			m.logger,
		)
		m.alertStream = al
		go al.Run(ctx)
	}

	return nil
}

// Stop gracefully shuts down all virtual cameras, WS-Discovery, DVR proxy port services, and alertStream.
func (m *Manager) Stop(ctx context.Context) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.stopLocked(ctx)
}

func (m *Manager) stopLocked(ctx context.Context) {
	if m.wsd != nil {
		m.wsd.Stop()
		m.wsd = nil
	}
	if m.dvrDHCP != nil {
		m.dvrDHCP.Stop()
		m.dvrDHCP = nil
	}
	if m.dvrWebProxy != nil {
		_ = m.dvrWebProxy.Stop(ctx)
		m.dvrWebProxy = nil
	}
	if m.dvrSDKProxy != nil {
		_ = m.dvrSDKProxy.Stop()
		m.dvrSDKProxy = nil
	}
	if m.runCancel != nil {
		m.runCancel()
		m.runCancel = nil
	}
	for _, cam := range m.cameras {
		if cam.Running {
			_ = cam.ONVIF.Stop(ctx)
			_ = cam.RTSP.Stop()
			cam.Running = false
		}
	}
	m.alertStream = nil
}

func (m *Manager) handleMotionEvent(ev hikvision.MotionEvent) {
	m.mu.RLock()
	cam, ok := m.cameras[ev.ChannelID]
	m.mu.RUnlock()
	if !ok || !cam.Running {
		return
	}
	cam.ONVIF.Events.PublishMotion(ev.Active, ev.Timestamp)
}

// TriggerTestMotion injects a synthetic motion event into one virtual camera's ONVIF PullPoint broker.
func (m *Manager) TriggerTestMotion(channelID int) error {
	m.mu.RLock()
	cam, ok := m.cameras[channelID]
	m.mu.RUnlock()
	if !ok || !cam.Running {
		return fmt.Errorf("channel %d is not running", channelID)
	}
	cam.ONVIF.Events.PublishMotion(true, time.Now().UTC())
	go func() {
		time.Sleep(3 * time.Second)
		cam.ONVIF.Events.PublishMotion(false, time.Now().UTC())
	}()
	return nil
}

// ConfigCopy returns a deep-enough copy of the current config for API inspection/editing.
func (m *Manager) ConfigCopy(redactSecrets bool) config.Config {
	m.mu.RLock()
	defer m.mu.RUnlock()
	cp := *m.cfg
	cp.Channels = make([]config.ChannelConfig, len(m.cfg.Channels))
	for i, ch := range m.cfg.Channels {
		chCopy := ch
		if ch.SubStream != nil {
			sub := *ch.SubStream
			chCopy.SubStream = &sub
		}
		cp.Channels[i] = chCopy
	}
	if redactSecrets {
		if cp.DVR.Password != "" {
			cp.DVR.Password = "••••••••"
		}
		if cp.ONVIF.Password != "" {
			cp.ONVIF.Password = "••••••••"
		}
	}
	return cp
}

// UpdateConfig validates, optionally saves to disk, and hot-reloads all virtual camera servers.
func (m *Manager) UpdateConfig(parentCtx context.Context, newCfg *config.Config, save bool) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	// Preserve existing passwords if UI sent masked placeholders back.
	if newCfg.DVR.Password == "••••••••" {
		newCfg.DVR.Password = m.cfg.DVR.Password
	}
	if newCfg.ONVIF.Password == "••••••••" {
		newCfg.ONVIF.Password = m.cfg.ONVIF.Password
	}

	newCfg.ApplyDefaults()
	if err := newCfg.Validate(); err != nil {
		return err
	}
	if save && m.configPath != "" {
		if err := config.Save(m.configPath, newCfg); err != nil {
			return err
		}
	}

	stopCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	m.stopLocked(stopCtx)

	m.cfg = newCfg
	return m.startLocked(parentCtx)
}

// DiscoverDVR queries the Hikvision DVR over ISAPI using either provided or configured credentials.
func (m *Manager) DiscoverDVR(ctx context.Context, host string, httpPort, rtspPort int, user, pass string) (*hikvision.DiscoveryResult, error) {
	m.mu.RLock()
	cur := m.cfg.DVR
	m.mu.RUnlock()

	if host == "" {
		host = cur.Host
	}
	if httpPort <= 0 {
		httpPort = cur.HTTPPort
	}
	if rtspPort <= 0 {
		rtspPort = cur.RTSPPort
	}
	if user == "" {
		user = cur.Username
	}
	if pass == "" || pass == "••••••••" {
		pass = cur.Password
	}

	client := hikvision.NewClient(host, httpPort, rtspPort, user, pass, 8*time.Second)
	return client.Discover(ctx)
}

// FetchChannelSnapshot returns a live or fallback JPEG for the Web UI preview grid.
func (m *Manager) FetchChannelSnapshot(ctx context.Context, channelID int, isSub bool) ([]byte, string, error) {
	m.mu.RLock()
	cam, ok := m.cameras[channelID]
	m.mu.RUnlock()
	if !ok {
		return nil, "", fmt.Errorf("channel %d not found", channelID)
	}
	return cam.Snapshot.Get(ctx, isSub)
}

// Status returns a full system + per-camera telemetry snapshot.
func (m *Manager) Status() SystemStatus {
	m.mu.RLock()
	defer m.mu.RUnlock()

	var mem runtime.MemStats
	runtime.ReadMemStats(&mem)

	var probes, replies int64
	if m.wsd != nil {
		probes, replies = m.wsd.Stats()
	}
	var alertConn bool
	var alertTotal int64
	if m.alertStream != nil {
		alertConn = m.alertStream.Connected()
		alertTotal = m.alertStream.EventsTotal()
	}

	advIP := m.cfg.Network.AdvertiseIP
	if advIP == "" {
		advIP = config.DetectPrimaryIP()
	}

	dpStatus := DVRPortStatus{
		Enabled:       m.cfg.Network.DVRPort.Enabled,
		Interface:     m.cfg.Network.DVRPort.EffectiveInterface(),
		VLANID:        m.cfg.Network.DVRPort.VLANID,
		LocalCIDR:     m.cfg.Network.DVRPort.LocalCIDR,
		HostRouteOnly: m.cfg.Network.DVRPort.HostRouteOnly,
	}
	if m.dvrDHCP != nil {
		dpStatus.DHCP = m.dvrDHCP.Stats()
	}
	if m.dvrWebProxy != nil {
		_, port, _ := net.SplitHostPort(m.dvrWebProxy.Addr())
		if port != "" {
			dpStatus.WebProxyURL = fmt.Sprintf("http://%s:%s", advIP, port)
		}
		dpStatus.WebProxyReqs = m.dvrWebProxy.Requests()
	}
	if m.dvrSDKProxy != nil {
		dpStatus.SDKProxyAddr = m.dvrSDKProxy.Addr()
	}

	st := SystemStatus{
		Version:          m.version,
		StartedAt:        m.startedAt,
		UptimeSeconds:    int64(time.Since(m.startedAt).Seconds()),
		HostOS:           runtime.GOOS,
		HostArch:         runtime.GOARCH,
		NumCPU:           runtime.NumCPU(),
		GoRoutines:       runtime.NumGoroutine(),
		MemoryAllocMB:    float64(mem.Alloc) / (1024 * 1024),
		DVRHost:          m.cfg.DVR.Host,
		DVRModel:         m.cfg.DVR.Model,
		NetworkMode:      m.cfg.Network.Mode,
		UplinkInterface:  m.cfg.Network.EffectiveUplinkInterface(),
		AdvertiseIP:      advIP,
		WSDiscoveryOn:    m.cfg.Network.WSDiscovery,
		WSDProbesSeen:    probes,
		WSDRepliesSent:   replies,
		AlertStreamOn:    m.cfg.DVR.MotionEvents,
		AlertConnected:   alertConn,
		AlertEventsTotal: alertTotal,
		DVRPort:          dpStatus,
	}

	ids := make([]int, 0, len(m.cameras))
	for id := range m.cameras {
		ids = append(ids, id)
	}
	sort.Ints(ids)

	for _, id := range ids {
		cam := m.cameras[id]
		ch := cam.Config
		if ch.Enabled {
			st.EnabledChannels++
		}
		if cam.Running {
			st.RunningChannels++
		}

		rtspStats := cam.RTSP.Stats()
		st.ActiveStreams += rtspStats.ActiveConnections
		st.TotalBytesFromDVR += rtspStats.BytesFromDVR

		mainPath := ch.MainStream.RTSPPath
		if m.cfg.RTSP.Mode == config.RTSPModeRewrite {
			mainPath = fmt.Sprintf("/ch%d/main", ch.ID)
		}
		var subURL, subRes string
		if ch.SubStream != nil {
			subPath := ch.SubStream.RTSPPath
			if m.cfg.RTSP.Mode == config.RTSPModeRewrite {
				subPath = fmt.Sprintf("/ch%d/sub", ch.ID)
			}
			subURL = fmt.Sprintf("rtsp://%s:%d%s", cam.Identity.AdvertiseIP, ch.RTSPPort, subPath)
			subRes = fmt.Sprintf("%dx%d@%dfps", ch.SubStream.Width, ch.SubStream.Height, ch.SubStream.FPS)
		}

		codecWarn := ""
		if strings.EqualFold(ch.MainStream.Codec, "H265") {
			codecWarn = "H.265 detected — UniFi Protect ONVIF requires H.264 on DVR channel settings"
		}

		st.Cameras = append(st.Cameras, CameraStatus{
			ID:            ch.ID,
			Name:          ch.Name,
			Enabled:       ch.Enabled,
			Running:       cam.Running,
			StartError:    cam.StartError,
			MAC:           ch.MAC,
			UUID:          ch.UUID,
			AdvertiseIP:   cam.Identity.AdvertiseIP,
			ONVIFPort:     ch.ONVIFPort,
			RTSPPort:      ch.RTSPPort,
			AdoptTarget:   fmt.Sprintf("%s:%d", cam.Identity.AdvertiseIP, ch.ONVIFPort),
			ONVIFURL:      fmt.Sprintf("http://%s:%d/onvif/device_service", cam.Identity.AdvertiseIP, ch.ONVIFPort),
			MainRTSPURL:   fmt.Sprintf("rtsp://%s:%d%s", cam.Identity.AdvertiseIP, ch.RTSPPort, mainPath),
			SubRTSPURL:    subURL,
			MainCodec:     ch.MainStream.Codec,
			MainRes:       fmt.Sprintf("%dx%d@%dfps", ch.MainStream.Width, ch.MainStream.Height, ch.MainStream.FPS),
			SubRes:        subRes,
			CodecWarning:  codecWarn,
			ONVIFStats:    cam.ONVIF.Stats(),
			RTSPStats:     rtspStats,
			SnapshotStats: cam.Snapshot.Stats(),
		})
	}
	return st
}

// DiagnoseChannel executes live ONVIF SOAP, snapshot, and DVR RTSP reachability checks for one channel.
func (m *Manager) DiagnoseChannel(ctx context.Context, channelID int) (*DiagnosticReport, error) {
	m.mu.RLock()
	cam, ok := m.cameras[channelID]
	cfg := m.cfg
	m.mu.RUnlock()
	if !ok {
		return nil, fmt.Errorf("channel %d not found", channelID)
	}

	report := &DiagnosticReport{
		ChannelID: channelID,
		Name:      cam.Config.Name,
		OverallOK: true,
	}
	add := func(name string, ok bool, detail string, d time.Duration) {
		if !ok {
			report.OverallOK = false
		}
		report.Checks = append(report.Checks, DiagnosticCheck{
			Name:    name,
			OK:      ok,
			Detail:  detail,
			Latency: d.Round(time.Millisecond).String(),
		})
	}

	if !cam.Running {
		add("Virtual Camera Service", false, "Camera is not running: "+cam.StartError, 0)
		return report, nil
	}

	onvifUser, onvifPass := cfg.EffectiveONVIFCredentials()
	baseURL := "http://" + cam.ONVIF.Addr()
	httpClient := &http.Client{Timeout: 4 * time.Second}

	// Build WS-Security header
	created := time.Now().UTC().Format("2006-01-02T15:04:05Z")
	nonceB64, digestB64 := onvif.ComputeWSSEDigest([]byte("camerasplit-diag"), created, onvifPass)
	wsse := fmt.Sprintf(`<s:Header><wsse:Security xmlns:wsse="http://docs.oasis-open.org/wss/2004/01/oasis-200401-wss-wssecurity-secext-1.0.xsd" xmlns:wsu="http://docs.oasis-open.org/wss/2004/01/oasis-200401-wss-wssecurity-utility-1.0.xsd"><wsse:UsernameToken><wsse:Username>%s</wsse:Username><wsse:Password Type="http://docs.oasis-open.org/wss/2004/01/oasis-200401-wss-username-token-profile-1.0#PasswordDigest">%s</wsse:Password><wsse:Nonce>%s</wsse:Nonce><wsu:Created>%s</wsu:Created></wsse:UsernameToken></wsse:Security></s:Header>`,
		onvifUser, digestB64, nonceB64, created)

	soapCall := func(path, soapBody string) (int, string, time.Duration, error) {
		t0 := time.Now()
		req, _ := http.NewRequestWithContext(ctx, http.MethodPost, baseURL+path, strings.NewReader(soapBody))
		req.Header.Set("Content-Type", "application/soap+xml; charset=utf-8")
		resp, err := httpClient.Do(req)
		if err != nil {
			return 0, "", time.Since(t0), err
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b), time.Since(t0), nil
	}

	// 1. ONVIF GetSystemDateAndTime
	code, body, dur, err := soapCall("/onvif/device_service", `<s:Envelope xmlns:s="http://www.w3.org/2003/05/soap-envelope"><s:Body><tds:GetSystemDateAndTime xmlns:tds="http://www.onvif.org/ver10/device/wsdl"/></s:Body></s:Envelope>`)
	add("ONVIF GetSystemDateAndTime", err == nil && code == 200 && strings.Contains(body, "UTCDateTime"), fmt.Sprintf("HTTP %d", code), dur)

	// 2. ONVIF GetNetworkInterfaces (verify unique MAC)
	code, body, dur, err = soapCall("/onvif/device_service", `<s:Envelope xmlns:s="http://www.w3.org/2003/05/soap-envelope">`+wsse+`<s:Body><tds:GetNetworkInterfaces xmlns:tds="http://www.onvif.org/ver10/device/wsdl"/></s:Body></s:Envelope>`)
	macMatch := err == nil && code == 200 && strings.Contains(strings.ToLower(body), strings.ToLower(cam.Config.MAC))
	add("ONVIF GetNetworkInterfaces (Unique MAC)", macMatch, fmt.Sprintf("MAC %s advertised (HTTP %d)", cam.Config.MAC, code), dur)

	// 3. ONVIF GetProfiles + GetStreamUri
	code, body, dur, err = soapCall("/onvif/media_service", `<s:Envelope xmlns:s="http://www.w3.org/2003/05/soap-envelope">`+wsse+`<s:Body><trt:GetStreamUri xmlns:trt="http://www.onvif.org/ver10/media/wsdl"><trt:ProfileToken>Profile_Main</trt:ProfileToken></trt:GetStreamUri></s:Body></s:Envelope>`)
	uriOK := err == nil && code == 200 && strings.Contains(body, "rtsp://")
	add("ONVIF GetStreamUri (Main Profile)", uriOK, fmt.Sprintf("HTTP %d", code), dur)

	// 4. Local RTSP Proxy TCP listener check
	t0 := time.Now()
	cProxy, err := net.DialTimeout("tcp", cam.RTSP.Addr(), 2*time.Second)
	if err == nil {
		_ = cProxy.Close()
		add("Virtual RTSP Proxy Listener", true, "Listening on "+cam.RTSP.Addr(), time.Since(t0))
	} else {
		add("Virtual RTSP Proxy Listener", false, err.Error(), time.Since(t0))
	}

	// 5. Upstream Hikvision DVR RTSP reachability
	dvrRTSP := net.JoinHostPort(cfg.DVR.Host, fmt.Sprintf("%d", cfg.DVR.RTSPPort))
	t0 = time.Now()
	cDVR, err := net.DialTimeout("tcp", dvrRTSP, 3*time.Second)
	if err == nil {
		_ = cDVR.Close()
		add("Upstream DVR RTSP Port", true, "Reachable at "+dvrRTSP, time.Since(t0))
	} else {
		add("Upstream DVR RTSP Port", false, fmt.Sprintf("%s unreachable: %v", dvrRTSP, err), time.Since(t0))
	}

	// 6. Snapshot endpoint
	t0 = time.Now()
	snapReq, _ := http.NewRequestWithContext(ctx, http.MethodGet, baseURL+"/snapshot/main", nil)
	snapResp, err := httpClient.Do(snapReq)
	if err == nil {
		n, _ := io.Copy(io.Discard, snapResp.Body)
		_ = snapResp.Body.Close()
		add("ONVIF Snapshot Endpoint", snapResp.StatusCode == 200 && n > 100, fmt.Sprintf("HTTP %d (%d bytes %s)", snapResp.StatusCode, n, snapResp.Header.Get("Content-Type")), time.Since(t0))
	} else {
		add("ONVIF Snapshot Endpoint", false, err.Error(), time.Since(t0))
	}

	return report, nil
}
