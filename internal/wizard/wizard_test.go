package wizard

import (
	"bytes"
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BenSR/CameraSplit/internal/config"
	"github.com/BenSR/CameraSplit/internal/hikvision"
)

func probeOK(ctx context.Context, host string, httpPort int) error { return nil }

func TestWizardMacVLANWithDiscoveryAndSystemd(t *testing.T) {
	cfgPath := filepath.Join(t.TempDir(), "camerasplit.yaml")

	input := strings.Join([]string{
		"1",             // Step 1: Model: DS-7216HUHI-K2
		"2",             // Step 2: Single-NIC Appliance (shared Management + Cameras)
		"192.168.10.64", // Step 3: DVR host
		"",              // HTTP 80
		"",              // RTSP 554
		"",              // user admin
		"Secret99",      // password
		"y",             // auto-discover
		"1",             // Step 4: keep discovered channels
		"y",             // motion events
		"1",             // Step 5: MacVLAN mode
		"1",             // NIC eno1
		"0",             // Uplink VLAN 0 (untagged)
		"",              // subnet 192.168.10.0/24
		"",              // gw 192.168.10.1
		"",              // ip_start 192.168.10.201
		"1",             // ports 8000/8554
		"y",             // WS-Discovery
		"1",             // Step 6: Auth: DVR creds
		"1",             // RTSP: passthrough
		"y",             // Web UI
		"",              // Web port 8090
		"y",             // Step 7: Save
		"1",             // Cutover: 1 = Go live NOW
	}, "\n") + "\n"

	var out bytes.Buffer
	var netCalled, svcCalled, stageCalled bool

	w := New(Options{
		ConfigPath: cfgPath,
		BinaryPath: "/usr/local/bin/camerasplit",
		In:         strings.NewReader(input),
		Out:        &out,
		IsRoot:     true,
		NoColor:    true,
		ListIfaces: func() []map[string]string {
			return []map[string]string{
				{"name": "eno1", "ip": "192.168.10.20", "cidr": "192.168.10.20/24", "subnet": "192.168.10.0/24", "mac": "aa:bb:cc:dd:ee:ff", "carrier": "up", "state": "up"},
			}
		},
		DefaultIface: func() string { return "eno1" },
		DefaultGW:    func() string { return "192.168.10.1" },
		PrimaryIP:    func() string { return "192.168.10.20" },
		ActiveSSHFn:  func() (string, string) { return "eno1", "192.168.10.20" },
		ProbeDVRFn:   probeOK,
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
		StageSvcFn: func(binaryPath, configPath string, withNetSetup bool) error {
			stageCalled = true
			return nil
		},
	})

	cfg, err := w.Run(context.Background())
	if err != nil {
		t.Fatalf("Wizard.Run failed: %v\nOutput:\n%s", err, out.String())
	}
	if !netCalled || !svcCalled || stageCalled {
		t.Fatalf("expected SetupNetFn (%v) and InstallSvcFn (%v) called and StageSvcFn (%v) not called", netCalled, svcCalled, stageCalled)
	}
	if !strings.Contains(out.String(), "PROTECTED") || !strings.Contains(out.String(), "[ACTIVE SSH - UDM DHCP]") {
		t.Errorf("expected active SSH protection banner & uplink tag in output:\n%s", out.String())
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

func TestWizardDualNICSwitchManagementAndCamera(t *testing.T) {
	cfgPath := filepath.Join(t.TempDir(), "camerasplit.yaml")

	// Appliance on switch:
	//   enp1s0 -> Management (normal UDM DHCP 192.168.1.50/24, gw 192.168.1.1, SSH active)
	//   enp2s0 -> Dedicated Camera Traffic NIC to switch/UDM (ADMIN DOWN / unaddressed, untagged Camera VLAN 192.168.20.0/24)
	input := strings.Join([]string{
		"1",               // Step 1: DS-7216HUHI-K2
		"",                // Step 2: accept default 1 (Dual-NIC Appliance — Management DHCP + Dedicated Camera NIC)
		"",                // accept auto-suggested enp2s0 (enp1s0 Management NIC excluded!)
		"192.168.1.64",    // Step 3: DVR on the switch/network
		"",                // HTTP 80
		"",                // RTSP 554
		"",                // admin
		"CamPass!",        // pass
		"n",               // skip live discovery in unit test
		"1",               // Step 4: keep all 16 channels
		"y",               // motion events
		"1",               // Step 5: MacVLAN (no NIC re-prompt since enp2s0 chosen in Step 2!)
		"0",               // untagged (switch port already on Camera VLAN)
		"192.168.20.0/24", // Camera VLAN subnet
		"",                // accept auto-guessed gateway 192.168.20.1 (NOT Management's 192.168.1.1!)
		"",                // accept auto-suggested ip_start 192.168.20.201
		"1",               // ports 8000/8554
		"y",               // WS-Discovery
		"1",               // Step 6: Auth: DVR creds
		"1",               // RTSP: passthrough
		"y",               // Web UI
		"",                // Web port 8090
		"y",               // Step 7: Save
		"2",               // Cutover: Stage for UDM cutover
	}, "\n") + "\n"

	var out bytes.Buffer
	var staged bool

	w := New(Options{
		ConfigPath: cfgPath,
		BinaryPath: "/usr/local/bin/camerasplit",
		In:         strings.NewReader(input),
		Out:        &out,
		IsRoot:     true,
		NoColor:    true,
		ListIfaces: func() []map[string]string {
			return []map[string]string{
				{"name": "enp1s0", "ip": "192.168.1.50", "cidr": "192.168.1.50/24", "subnet": "192.168.1.0/24", "mac": "00:e0:4c:00:00:01", "carrier": "up", "state": "up"},
				{"name": "enp2s0", "ip": "", "cidr": "", "subnet": "", "mac": "00:e0:4c:00:00:02", "carrier": "down", "state": "down"},
			}
		},
		DefaultIface: func() string { return "enp1s0" },
		DefaultGW:    func() string { return "192.168.1.1" },
		PrimaryIP:    func() string { return "192.168.1.50" },
		ActiveSSHFn:  func() (string, string) { return "enp1s0", "192.168.1.50" },
		ProbeDVRFn:   probeOK,
		StageSvcFn: func(binaryPath, configPath string, withNetSetup bool) error {
			staged = true
			return nil
		},
	})

	cfg, err := w.Run(context.Background())
	if err != nil {
		t.Fatalf("Dual-NIC Switch Wizard.Run failed: %v\nOutput:\n%s", err, out.String())
	}
	if !staged {
		t.Fatalf("expected StageSvcFn to be called")
	}
	if cfg.Network.DVRPort.Enabled {
		t.Errorf("expected DVRPort disabled for switch-connected Dual-NIC appliance")
	}
	if cfg.Network.Interface != "enp2s0" || cfg.Network.VLANID != 0 {
		t.Errorf("expected dedicated Camera NIC enp2s0 untagged, got iface=%s vlan=%d", cfg.Network.Interface, cfg.Network.VLANID)
	}
	if cfg.Network.MacVLAN.Gateway != "192.168.20.1" {
		t.Errorf("expected smart gateway default 192.168.20.1 (not management 192.168.1.1), got %s", cfg.Network.MacVLAN.Gateway)
	}
	if cfg.Channels[0].BindIP != "192.168.20.201" || cfg.Channels[15].BindIP != "192.168.20.216" {
		t.Errorf("unexpected camera IPs: ch1=%s ch16=%s", cfg.Channels[0].BindIP, cfg.Channels[15].BindIP)
	}
	if !strings.Contains(out.String(), "ADMIN DOWN") || !strings.Contains(out.String(), "Management NIC  : enp1s0") || !strings.Contains(out.String(), "Camera NIC      : enp2s0") {
		t.Errorf("expected ADMIN DOWN label and Management/Camera NIC summary in output:\n%s", out.String())
	}
}

func TestWizardDualNICDVRProxyPortPreSetupAndStagedCutover(t *testing.T) {
	cfgPath := filepath.Join(t.TempDir(), "camerasplit.yaml")

	// Simulate 4-NIC server over SSH on enp1s0 with optional Isolated DVR Proxy Port:
	//   enp1s0 -> Active SSH + UDM uplink (stays on UDM DHCP; excluded from DVR NIC picker!)
	//   enp2s0 -> Direct cable to Hikvision DS-7216HUHI-K2 (LINK UP, VLAN 50, built-in DHCP 10.72.16.10, Web proxy :8091)
	//   enp3s0, enp4s0 -> unused spare ports
	input := strings.Join([]string{
		"1",               // Step 1: DS-7216HUHI-K2 (16ch)
		"3",               // Step 2: Option 3 = Isolated DVR Proxy Port!
		"",                // accept auto-suggested DVR NIC (enp2s0 — LINK UP; enp1s0 excluded!)
		"50",              // DVR Port VLAN 50
		"1",               // Built-in isolated DHCP server (10.72.16.1/24 -> 10.72.16.10)
		"y",               // Enable DVR Admin Web UI proxy
		"8091",            // Web proxy port
		"y",               // Bring up DVR proxy port & lease IP via DHCP right now before Step 3!
		"",                // Step 3: accept DVR host 10.72.16.10 (auto-filled by Step 2!)
		"",                // HTTP 80
		"",                // RTSP 554
		"",                // admin
		"HikPass!",        // pass
		"y",               // auto-discover immediately over the already-leased DVR port
		"1",               // Step 4: keep discovered channels
		"y",               // motion events
		"1",               // Step 5: MacVLAN mode on UDM uplink
		"",                // accept auto-suggested Uplink NIC (enp1s0 [ACTIVE SSH - UDM DHCP]; enp2s0 excluded!)
		"20",              // Uplink VLAN 20
		"192.168.20.0/24", // Uplink VLAN subnet
		"192.168.20.1",    // UDM gateway
		"192.168.20.201",  // First camera IP
		"1",               // Ports 8000/8554
		"y",               // WS-Discovery
		"1",               // Step 6: Auth: DVR creds
		"1",               // RTSP: passthrough
		"y",               // Web UI
		"",                // Web port 8090
		"y",               // Step 7: Save
		"2",               // Cutover: 2 = Stage for UDM cutover (do NOT start MacVLAN yet!)
	}, "\n") + "\n"

	var out bytes.Buffer
	var order []string
	var netCalled, installCalled, stageCalled bool

	w := New(Options{
		ConfigPath: cfgPath,
		BinaryPath: "/usr/local/bin/camerasplit",
		In:         strings.NewReader(input),
		Out:        &out,
		IsRoot:     true,
		NoColor:    true,
		ListIfaces: func() []map[string]string {
			return []map[string]string{
				{"name": "enp1s0", "ip": "192.168.1.50", "cidr": "192.168.1.50/24", "subnet": "192.168.1.0/24", "mac": "00:e0:4c:00:00:01", "carrier": "up", "state": "up"},
				{"name": "enp2s0", "ip": "", "cidr": "", "subnet": "", "mac": "00:e0:4c:00:00:02", "carrier": "up", "state": "up"},
				{"name": "enp3s0", "ip": "", "cidr": "", "subnet": "", "mac": "00:e0:4c:00:00:03", "carrier": "down", "state": "down"},
				{"name": "enp4s0", "ip": "", "cidr": "", "subnet": "", "mac": "00:e0:4c:00:00:04", "carrier": "down", "state": "down"},
			}
		},
		DefaultIface: func() string { return "enp1s0" },
		DefaultGW:    func() string { return "192.168.1.1" },
		PrimaryIP:    func() string { return "192.168.1.50" },
		ActiveSSHFn:  func() (string, string) { return "enp1s0", "192.168.1.50" },
		SetupDVRPortFn: func(cfg *config.Config) error {
			order = append(order, "dvr_port_up")
			if cfg.Network.DVRPort.Interface != "enp2s0" {
				t.Errorf("expected DVR port enp2s0, got %s", cfg.Network.DVRPort.Interface)
			}
			return nil
		},
		BootstrapDVRDHCPFn: func(ctx context.Context, cfg *config.Config) (bool, string, error) {
			order = append(order, "dvr_dhcp_lease")
			return true, "4c:bd:8f:ae:4f:a3", nil
		},
		StartDVRWebProxyFn: func(cfg *config.Config) (func(), error) {
			order = append(order, "dvr_web_proxy_up")
			return func() {
				order = append(order, "dvr_web_proxy_stop")
			}, nil
		},
		ProbeDVRFn: probeOK,
		DiscoverFn: func(ctx context.Context, host string, httpPort, rtspPort int, user, pass string) (*hikvision.DiscoveryResult, error) {
			order = append(order, "discover")
			if host != "10.72.16.10" {
				t.Errorf("expected auto-filled DVR host 10.72.16.10, got %s", host)
			}
			res := &hikvision.DiscoveryResult{
				Device: hikvision.DeviceInfo{Model: "DS-7216HUHI-K2", FirmwareVersion: "V4.30.210"},
			}
			for ch := 1; ch <= 16; ch++ {
				def := config.DefaultHikvisionChannel(ch, config.NetworkModeMultiPort)
				res.Channels = append(res.Channels, hikvision.DiscoveredChannel{
					ID:            ch,
					Name:          def.Name,
					SignalPresent: true,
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
			installCalled = true
			return nil
		},
		StageSvcFn: func(binaryPath, configPath string, withNetSetup bool) error {
			stageCalled = true
			order = append(order, "stage_svc")
			if !withNetSetup {
				t.Errorf("expected withNetSetup=true for staged dual-NIC MacVLAN service")
			}
			return nil
		},
	})

	cfg, err := w.Run(context.Background())
	if err != nil {
		t.Fatalf("Dual-NIC Wizard.Run failed: %v\nOutput:\n%s", err, out.String())
	}

	// Verify exact SSH-safe execution sequence: DVR port UP -> DHCP lease -> live web proxy -> discovery -> staged cutover -> proxy stop.
	wantOrder := "dvr_port_up->dvr_dhcp_lease->dvr_web_proxy_up->discover->stage_svc->dvr_web_proxy_stop"
	if strings.Join(order, "->") != wantOrder {
		t.Fatalf("unexpected operation sequence: got %v, want %s", strings.Join(order, "->"), wantOrder)
	}
	if netCalled || installCalled || !stageCalled {
		t.Fatalf("staged cutover violated: netCalled=%v installCalled=%v stageCalled=%v", netCalled, installCalled, stageCalled)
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

func TestWizardSkipsCredentialsWhenDVRUnreachable(t *testing.T) {
	cfgPath := filepath.Join(t.TempDir(), "camerasplit.yaml")

	// Case 1: DVR DHCP lease does not arrive in Step 2 -> Step 3 must NOT ask for DVR username/password!
	input := strings.Join([]string{
		"1",   // Step 1: DS-7216HUHI-K2
		"3",   // Step 2: Isolated DVR Proxy Port
		"",    // eno4
		"0",   // untagged
		"1",   // Built-in DHCP -> 10.72.16.10
		"y",   // Web proxy
		"",    // :8091
		"y",   // Bring up eno4 now (DHCP bootstrap returns leased=false!)
		// Step 3: ZERO prompts! Automatically skipped because DVR is not reachable yet!
		"1",   // Step 4: keep 16 channels
		"y",   // motion events
		"1",   // Step 5: MacVLAN
		"",    // eno3
		"0",   // untagged
		"",    // 192.168.0.0/24
		"",    // 192.168.0.1
		"",    // 192.168.0.201
		"1",   // ports 8000/8554
		"y",   // WS-Discovery
		"1",   // Step 6: ONVIF auth
		"1",   // RTSP passthrough
		"y",   // Web UI
		"",    // :8090
		"y",   // Step 7: Save
		"2",   // Stage for UDM cutover
	}, "\n") + "\n"

	var out bytes.Buffer
	discoverCalled := false

	w := New(Options{
		ConfigPath: cfgPath,
		BinaryPath: "/usr/local/bin/camerasplit",
		In:         strings.NewReader(input),
		Out:        &out,
		IsRoot:     true,
		NoColor:    true,
		ListIfaces: func() []map[string]string {
			return []map[string]string{
				{"name": "eno3", "ip": "192.168.0.90", "cidr": "192.168.0.90/24", "subnet": "192.168.0.0/24", "mac": "ac:1f:6b:e0:65:7c", "carrier": "up", "state": "up"},
				{"name": "eno4", "ip": "", "cidr": "", "subnet": "", "mac": "ac:1f:6b:e0:65:7d", "carrier": "up", "state": "up"},
			}
		},
		DefaultIface: func() string { return "eno3" },
		DefaultGW:    func() string { return "192.168.0.1" },
		PrimaryIP:    func() string { return "192.168.0.90" },
		ActiveSSHFn:  func() (string, string) { return "eno3", "192.168.0.90" },
		SetupDVRPortFn: func(cfg *config.Config) error { return nil },
		BootstrapDVRDHCPFn: func(ctx context.Context, cfg *config.Config) (bool, string, error) {
			return false, "", nil
		},
		ProbeDVRFn: func(ctx context.Context, host string, httpPort int) error {
			return errors.New("no route to host")
		},
		DiscoverFn: func(ctx context.Context, host string, httpPort, rtspPort int, user, pass string) (*hikvision.DiscoveryResult, error) {
			discoverCalled = true
			return nil, errors.New("should not be called")
		},
		StageSvcFn: func(binaryPath, configPath string, withNetSetup bool) error { return nil },
	})

	cfg, err := w.Run(context.Background())
	if err != nil {
		t.Fatalf("Wizard.Run failed: %v\nOutput:\n%s", err, out.String())
	}
	if discoverCalled {
		t.Errorf("DiscoverFn should not be called when DVR is unreachable")
	}
	if strings.Contains(out.String(), "DVR password") || strings.Contains(out.String(), "DVR username") {
		t.Errorf("wizard should NOT prompt for DVR username/password when DVR is unreachable:\n%s", out.String())
	}
	if cfg.DVR.Host != "10.72.16.10" {
		t.Errorf("expected DVR host 10.72.16.10 preserved, got %s", cfg.DVR.Host)
	}
}

func TestWizardMultiPortAndChannelEditor(t *testing.T) {
	cfgPath := filepath.Join(t.TempDir(), "camerasplit.yaml")

	input := strings.Join([]string{
		"3",                   // Step 1: Model: 4-channel
		"2",                   // Step 2: Single-NIC Appliance
		"10.0.0.50",           // Step 3: DVR host
		"",                    // HTTP 80
		"",                    // RTSP 554
		"",                    // admin
		"pw123",               // pass
		"n",                   // skip live discovery
		"3",                   // Step 4: interactive channel editor
		"rename 1 Front Door", // rename ch1
		"add 2",               // grow from 4 -> 6 channels
		"remove 4",            // remove ch4 -> 5 channels total (1,2,3,5,6)
		"3",                   // disable ch3
		"done",                // finish editor
		"n",                   // motion events off
		"2",                   // Step 5: Multi-Port mode
		"10.0.0.10",           // advertise IP
		"8001",                // base ONVIF port
		"8555",                // base RTSP port
		"y",                   // WS-Discovery
		"3",                   // Step 6: Passthrough ONVIF auth
		"2",                   // Rewrite RTSP mode
		"y",                   // Web UI
		"8095",                // Web port
		"y",                   // Step 7: Save
	}, "\n") + "\n"

	var out bytes.Buffer
	w := New(Options{
		ConfigPath:  cfgPath,
		In:          strings.NewReader(input),
		Out:         &out,
		IsRoot:      false,
		NoColor:     true,
		PrimaryIP:   func() string { return "10.0.0.10" },
		ActiveSSHFn: func() (string, string) { return "", "" },
		ProbeDVRFn:  probeOK,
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
