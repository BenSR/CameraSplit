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

	// Simulate user pressing Enter on recommended defaults and typing DVR IP & password:
	// Step 1: Model -> 1 (DS-7216HUHI-K2)
	// Step 2: DVR Host=192.168.10.64, HTTP=80, RTSP=554, user=admin, pass=Secret99, discover=y
	// Step 3: Channels -> 1 (keep discovered), motion=y
	// Step 4: Network -> 1 (MacVLAN), NIC=1 (eno1), subnet=default, gw=default, ipStart=default, ports=1 (8000/8554), wsd=y
	// Step 5: Auth=1 (DVR creds), RTSP=1 (passthrough), Web=y, WebPort=8090
	// Step 6: Save=y, ApplyMacVLAN=y, InstallSystemd=y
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
		"1",             // MacVLAN mode
		"1",             // NIC eno1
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
		"y",             // Setup MacVLAN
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
				{"name": "eno1", "ip": "192.168.10.20", "cidr": "192.168.10.20/24", "subnet": "192.168.10.0/24", "mac": "aa:bb:cc:dd:ee:ff"},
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
		InstallSvcFn: func(binaryPath, configPath string, withMacVLAN bool) error {
			svcCalled = true
			if !withMacVLAN {
				t.Errorf("expected withMacVLAN=true")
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
		"3-4",                 // disable ch3 & ch4
		"done",                // finish editor
		"n",                   // motion events off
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
	if !cfg.Channels[0].Enabled || !cfg.Channels[1].Enabled || cfg.Channels[2].Enabled || cfg.Channels[3].Enabled {
		t.Errorf("channel enable states unexpected: %v %v %v %v",
			cfg.Channels[0].Enabled, cfg.Channels[1].Enabled, cfg.Channels[2].Enabled, cfg.Channels[3].Enabled)
	}
	if cfg.Web.Listen != ":8095" || cfg.ONVIF.AuthMode != config.AuthModePassthrough || cfg.RTSP.Mode != config.RTSPModeRewrite {
		t.Errorf("service config mismatch: web=%s auth=%s rtsp=%s", cfg.Web.Listen, cfg.ONVIF.AuthMode, cfg.RTSP.Mode)
	}
}
