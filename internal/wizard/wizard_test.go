package wizard

import (
	"bytes"
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BenSR/CameraSplit/internal/config"
	"github.com/BenSR/CameraSplit/internal/hikvision"
)

func TestWizardMacVLANWithDiscoveryAndSystemd(t *testing.T) {
	cfgPath := filepath.Join(t.TempDir(), "camerasplit.yaml")

	input := strings.Join([]string{
		"1",             // Model: DS-7216HUHI-K2
		"192.168.10.64", // DVR host
		"",              // HTTP 80
		"",              // RTSP 554
		"",              // user admin
		"Secret99",      // password
		"y",             // auto-discover
		"1",             // keep discovered channels
		"y",             // motion events
		"1",             // DVR on same LAN
		"1",             // MacVLAN mode
		"1",             // NIC eno1
		"0",             // Uplink VLAN 0 (untagged)
		"",              // subnet 192.168.10.0/24
		"",              // gw 192.168.10.1
		"",              // ip_start 192.168.10.201
		"1",             // ports 8000/8554
		"y",             // WS-Discovery
		"1",             // Auth: DVR creds
		"1",             // RTSP: passthrough
		"y",             // Web UI
		"",              // Web port 8090
		"y",             // Save
		"y",             // Setup network
		"y",             // Install systemd
	}, "\n") + "\n"

	var out bytes.Buffer
	var netCalled, svcCalled bool

	w := New(Options{
		ConfigPath: cfgPath,
		BinaryPath: "/usr/local/bin/camerasplit",
		In:         strings.NewReader(input),
		Out:        &out,
		IsRoot:     true,
		NoColor:    true,
		ListIfaces: func() []map[string]string {
			return []map[string]string{
				{"name": "eno1", "ip": "192.168.10.20", "cidr": "192.168.10.20/24", "subnet": "192.168.10.0/24", "mac": "aa:bb:cc:dd:ee:ff", "carrier": "up"},
			}
		},
		DefaultIface: func() string { return "eno1" },
		DefaultGW:    func() string { return "192.168.10.1" },
		PrimaryIP:    func() string { return "192.168.10.20" },
		DiscoverFn: func(ctx context.Context, host string, httpPort, rtspPort int, user, pass string) (*hikvision.DiscoveryResult, error) {
			res := &hikvision.DiscoveryResult{
				Device: hikvision.DeviceInfo{Model: "DS-7216HUHI-K2", FirmwareVersion: "V4.30.210"},
			}
			for ch := 1; ch <= 16; ch++ {
				def := config.DefaultHikvisionChannel(ch, config.NetworkModeMultiPort)
				res.Channels = append(res.Channels, hikvision.DiscoveredChannel{
					ID:            ch,
					Name:          def.Name,
					SignalPresent: ch <= 12,
					MainStream:    def.MainStream,
					SubStream:     def.SubStream,
				})
			}
			return res, nil
		},
		SetupNetFn: func(cfg *config.Config) error {
			netCalled = true
			return nil
		},
		InstallSvcFn: func(binaryPath, configPath string, withNetSetup bool) error {
			svcCalled = true
			if !withNetSetup {
				t.Errorf("expected withNetSetup=true")
			}
			return nil
		},
	})

	cfg, err := w.Run(context.Background())
	if err != nil {
		t.Fatalf("Wizard.Run failed: %v\nOutput:\n%s", err, out.String())
	}
	if !netCalled || !svcCalled {
		t.Fatalf("expected SetupNetFn (%v) and InstallSvcFn (%v) to be called", netCalled, svcCalled)
	}

	loaded, err := config.Load(cfgPath)
	if err != nil {
		t.Fatalf("saved config failed to load: %v", err)
	}
	if loaded.DVR.Host != "192.168.10.64" || loaded.DVR.Password != "Secret99" {
		t.Errorf("DVR mismatch: %+v", loaded.DVR)
	}
	if loaded.Network.Mode != config.NetworkModeMacVLAN || loaded.Network.Interface != "eno1" {
		t.Errorf("Network mismatch: %+v", loaded.Network)
	}
	if loaded.Channels[0].BindIP != "192.168.10.201" || loaded.Channels[11].BindIP != "192.168.10.212" {
		t.Errorf("MacVLAN bind IPs unexpected: ch1=%s ch12=%s", loaded.Channels[0].BindIP, loaded.Channels[11].BindIP)
	}
	enabled := 0
	for _, ch := range cfg.Channels {
		if ch.Enabled {
			enabled++
		}
	}
	if enabled != 12 {
		t.Errorf("expected 12 enabled channels from discovery, got %d", enabled)
	}
}

func TestWizardDualNICDVRProxyPort(t *testing.T) {
	cfgPath := filepath.Join(t.TempDir(), "camerasplit.yaml")

	// Simulate 4-NIC server:
	//   enp1s0 -> UDM uplink (VLAN 20, MacVLAN cameras 192.168.20.201..216)
	//   enp2s0 -> Direct cable to Hikvision DS-7216HUHI-K2 (LINK UP, VLAN 50, built-in DHCP 10.72.16.10, Web proxy :8091)
	//   enp3s0, enp4s0 -> unused spare ports
	input := strings.Join([]string{
		"1",              // DS-7216HUHI-K2 (16ch)
		"10.72.16.10",    // DVR host
		"",               // HTTP 80
		"",               // RTSP 554
		"",               // admin
		"HikPass!",       // pass
		"n",              // skip live discovery before NIC setup
		"1",              // keep all 16 channels
		"y",              // motion events
		"2",              // Dedicated DVR Proxy NIC!
		"",               // accept auto-suggested DVR NIC (enp2s0 — LINK UP!)
		"50",             // DVR Port VLAN 50
		"1",              // Built-in isolated DHCP server (10.72.16.1/24 -> 10.72.16.10)
		"y",              // Enable DVR Admin Web UI proxy
		"8091",           // Web proxy port
		"1",              // MacVLAN mode on UDM uplink
		"",               // accept auto-suggested Uplink NIC (enp1s0; enp2s0 excluded!)
		"20",             // Uplink VLAN 20
		"192.168.20.0/24", // Uplink VLAN subnet
		"192.168.20.1",   // UDM gateway
		"192.168.20.201", // First camera IP
		"1",              // Ports 8000/8554
		"y",              // WS-Discovery
		"1",              // Auth: DVR creds
		"1",              // RTSP: passthrough
		"y",              // Web UI
		"",               // Web port 8090
		"y",              // Save
		"y",              // Apply network setup
		"y",              // Install systemd
	}, "\n") + "\n"

	var out bytes.Buffer
	w := New(Options{
		ConfigPath: cfgPath,
		BinaryPath: "/usr/local/bin/camerasplit",
		In:         strings.NewReader(input),
		Out:        &out,
		IsRoot:     true,
		NoColor:    true,
		ListIfaces: func() []map[string]string {
			return []map[string]string{
				{"name": "enp1s0", "ip": "192.168.1.50", "cidr": "192.168.1.50/24", "subnet": "192.168.1.0/24", "mac": "00:e0:4c:00:00:01", "carrier": "up"},
				{"name": "enp2s0", "ip": "", "cidr": "", "subnet": "", "mac": "00:e0:4c:00:00:02", "carrier": "up"},
				{"name": "enp3s0", "ip": "", "cidr": "", "subnet": "", "mac": "00:e0:4c:00:00:03", "carrier": "down"},
				{"name": "enp4s0", "ip": "", "cidr": "", "subnet": "", "mac": "00:e0:4c:00:00:04", "carrier": "down"},
			}
		},
		DefaultIface: func() string { return "enp1s0" },
		DefaultGW:    func() string { return "192.168.1.1" },
		PrimaryIP:    func() string { return "192.168.1.50" },
		SetupNetFn:   func(cfg *config.Config) error { return nil },
		InstallSvcFn: func(binaryPath, configPath string, withNetSetup bool) error { return nil },
	})

	cfg, err := w.Run(context.Background())
	if err != nil {
		t.Fatalf("Dual-NIC Wizard.Run failed: %v\nOutput:\n%s", err, out.String())
	}

	if !cfg.Network.DVRPort.Enabled || cfg.Network.DVRPort.Interface != "enp2s0" || cfg.Network.DVRPort.VLANID != 50 {
		t.Errorf("DVRPort unexpected: %+v", cfg.Network.DVRPort)
	}
	if !cfg.Network.DVRPort.DHCP || cfg.Network.DVRPort.LocalCIDR != "10.72.16.1/24" || cfg.Network.DVRPort.WebProxyListen != ":8091" {
		t.Errorf("DVRPort DHCP/proxy unexpected: %+v", cfg.Network.DVRPort)
	}
	if cfg.Network.Interface != "enp1s0" || cfg.Network.VLANID != 20 {
		t.Errorf("Uplink unexpected: iface=%s vlan=%d", cfg.Network.Interface, cfg.Network.VLANID)
	}
	if cfg.Channels[0].BindIP != "192.168.20.201" || cfg.Channels[15].BindIP != "192.168.20.216" {
		t.Errorf("Camera IPs unexpected: ch1=%s ch16=%s", cfg.Channels[0].BindIP, cfg.Channels[15].BindIP)
	}
}

func TestWizardMultiPortAndChannelEditor(t *testing.T) {
	cfgPath := filepath.Join(t.TempDir(), "camerasplit.yaml")

	input := strings.Join([]string{
		"3",                   // Model: 4-channel
		"10.0.0.50",           // DVR host
		"",                    // HTTP 80
		"",                    // RTSP 554
		"",                    // admin
		"pw123",               // pass
		"n",                   // skip live discovery
		"3",                   // interactive channel editor
		"rename 1 Front Door", // rename ch1
		"add 2",               // grow from 4 -> 6 channels
		"remove 4",            // remove ch4 -> 5 channels total (1,2,3,5,6)
		"3",                   // disable ch3
		"done",                // finish editor
		"n",                   // motion events off
		"1",                   // DVR on same LAN
		"2",                   // Multi-Port mode
		"10.0.0.10",           // advertise IP
		"8001",                // base ONVIF port
		"8555",                // base RTSP port
		"y",                   // WS-Discovery
		"3",                   // Passthrough ONVIF auth
		"2",                   // Rewrite RTSP mode
		"y",                   // Web UI
		"8095",                // Web port
		"y",                   // Save
	}, "\n") + "\n"

	var out bytes.Buffer
	w := New(Options{
		ConfigPath: cfgPath,
		In:         strings.NewReader(input),
		Out:        &out,
		IsRoot:     false,
		NoColor:    true,
		PrimaryIP:  func() string { return "10.0.0.10" },
	})

	cfg, err := w.Run(context.Background())
	if err != nil {
		t.Fatalf("Wizard.Run failed: %v\nOutput:\n%s", err, out.String())
	}
	if cfg.Network.Mode != config.NetworkModeMultiPort || cfg.Channels[0].Name != "Front Door" {
		t.Errorf("unexpected result: mode=%s ch1=%s", cfg.Network.Mode, cfg.Channels[0].Name)
	}
	if len(cfg.Channels) != 5 {
		t.Fatalf("expected 5 channels after add 2 & remove 4, got %d", len(cfg.Channels))
	}
	if !cfg.Channels[0].Enabled || !cfg.Channels[1].Enabled || cfg.Channels[2].Enabled || !cfg.Channels[3].Enabled || !cfg.Channels[4].Enabled {
		t.Errorf("channel enable states unexpected: %+v", cfg.Channels)
	}
	if cfg.Web.Listen != ":8095" || cfg.ONVIF.AuthMode != config.AuthModePassthrough || cfg.RTSP.Mode != config.RTSPModeRewrite {
		t.Errorf("service config mismatch: web=%s auth=%s rtsp=%s", cfg.Web.Listen, cfg.ONVIF.AuthMode, cfg.RTSP.Mode)
	}
}
