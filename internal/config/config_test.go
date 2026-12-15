package config

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestDefaultDS7216Config(t *testing.T) {
	cfg := DefaultDS7216Config("192.168.1.64", "admin", "secret", 16)
	if err := cfg.Validate(); err != nil {
		t.Fatalf("expected valid default config, got: %v", err)
	}
	if len(cfg.Channels) != 16 {
		t.Fatalf("expected 16 channels, got %d", len(cfg.Channels))
	}

	macs := map[string]bool{}
	uuids := map[string]bool{}
	for i, ch := range cfg.Channels {
		wantID := i + 1
		if ch.ID != wantID {
			t.Errorf("channel[%d] ID = %d, want %d", i, ch.ID, wantID)
		}
		if macs[ch.MAC] {
			t.Errorf("duplicate MAC %s", ch.MAC)
		}
		macs[ch.MAC] = true
		if uuids[ch.UUID] {
			t.Errorf("duplicate UUID %s", ch.UUID)
		}
		uuids[ch.UUID] = true

		if want := "/Streaming/Channels/" + strings.TrimSpace(string(rune('0'+wantID/10))) + string(rune('0'+wantID%10)) + "01"; wantID >= 10 && ch.MainStream.RTSPPath != want {
			// Verify standard Hikvision path formatting for 2-digit channels (e.g. 1601)
			t.Errorf("channel %d main rtsp = %s, want %s", wantID, ch.MainStream.RTSPPath, want)
		}
		if ch.SubStream == nil {
			t.Errorf("channel %d expected sub_stream", wantID)
		}
	}
	if cfg.Channels[0].MainStream.RTSPPath != "/Streaming/Channels/101" {
		t.Errorf("ch1 main path = %s", cfg.Channels[0].MainStream.RTSPPath)
	}
	if cfg.Channels[15].MainStream.RTSPPath != "/Streaming/Channels/1601" {
		t.Errorf("ch16 main path = %s", cfg.Channels[15].MainStream.RTSPPath)
	}
	if cfg.Channels[15].SubStream.RTSPPath != "/Streaming/Channels/1602" {
		t.Errorf("ch16 sub path = %s", cfg.Channels[15].SubStream.RTSPPath)
	}
}

func TestSaveAndLoadRoundTrip(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "camerasplit.yaml")

	orig := DefaultDS7216Config("10.0.0.50", "admin", "p@ss123", 16)
	orig.Channels[0].Name = "Front Driveway"
	if err := Save(path, orig); err != nil {
		t.Fatalf("Save failed: %v", err)
	}

	loaded, err := Load(path)
	if err != nil {
		t.Fatalf("Load failed: %v", err)
	}
	if loaded.DVR.Host != "10.0.0.50" || loaded.DVR.Password != "p@ss123" {
		t.Errorf("DVR mismatch: %+v", loaded.DVR)
	}
	if loaded.Channels[0].Name != "Front Driveway" {
		t.Errorf("Channel 1 name mismatch: %s", loaded.Channels[0].Name)
	}
	if loaded.Channels[0].MAC != orig.Channels[0].MAC || loaded.Channels[0].UUID != orig.Channels[0].UUID {
		t.Errorf("MAC/UUID changed on reload")
	}
}

func TestValidationCatchesDuplicatesAndConflicts(t *testing.T) {
	cfg := DefaultDS7216Config("192.168.1.64", "admin", "pw", 4)
	cfg.Channels[1].MAC = cfg.Channels[0].MAC
	if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "duplicate MAC") {
		t.Errorf("expected duplicate MAC error, got: %v", err)
	}

	cfg2 := DefaultDS7216Config("192.168.1.64", "admin", "pw", 4)
	cfg2.Channels[1].ONVIFPort = cfg2.Channels[0].ONVIFPort
	if err := cfg2.Validate(); err == nil || !strings.Contains(err.Error(), "port conflict") {
		t.Errorf("expected port conflict error, got: %v", err)
	}

	// MacVLAN mode allows identical ports across distinct bind IPs
	cfg3 := DefaultDS7216Config("192.168.1.64", "admin", "pw", 4)
	cfg3.Network.Mode = NetworkModeMacVLAN
	cfg3.Network.MacVLAN.IPStart = "192.168.1.201"
	for i := range cfg3.Channels {
		cfg3.Channels[i].BindIP = ""
		cfg3.Channels[i].ONVIFPort = 8000
		cfg3.Channels[i].RTSPPort = 8554
	}
	cfg3.ApplyDefaults()
	if err := cfg3.Validate(); err != nil {
		t.Errorf("expected valid macvlan config with shared ports on unique IPs, got: %v", err)
	}
	if cfg3.Channels[3].BindIP != "192.168.1.204" {
		t.Errorf("expected sequential bind_ip 192.168.1.204, got %s", cfg3.Channels[3].BindIP)
	}
}

func TestDVRPortAndVLANValidation(t *testing.T) {
	cfg := DefaultDS7216Config("10.72.16.10", "admin", "pw", 4)
	cfg.Network.Interface = "enp1s0"
	cfg.Network.VLANID = 20
	cfg.Network.DVRPort = DVRPortConfig{
		Enabled:        true,
		Interface:      "enp2s0",
		VLANID:         50,
		LocalCIDR:      "10.72.16.1/24",
		DHCP:           true,
		WebProxyListen: ":8091",
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("expected valid dual-NIC VLAN config, got: %v", err)
	}
	if cfg.Network.EffectiveUplinkInterface() != "enp1s0.20" {
		t.Errorf("uplink effective = %s", cfg.Network.EffectiveUplinkInterface())
	}
	if cfg.Network.DVRPort.EffectiveInterface() != "enp2s0.50" {
		t.Errorf("dvr effective = %s", cfg.Network.DVRPort.EffectiveInterface())
	}

	// Same NIC without different VLAN must fail
	bad := DefaultDS7216Config("10.72.16.10", "admin", "pw", 2)
	bad.Network.Interface = "enp1s0"
	bad.Network.DVRPort = DVRPortConfig{
		Enabled:   true,
		Interface: "enp1s0",
		LocalCIDR: "10.72.16.1/24",
	}
	if err := bad.Validate(); err == nil || !strings.Contains(err.Error(), "cannot be identical") {
		t.Errorf("expected identical interface error, got: %v", err)
	}

	// DHCP with DVR host outside subnet must fail
	badDHCP := DefaultDS7216Config("192.168.1.64", "admin", "pw", 2)
	badDHCP.Network.Interface = "enp1s0"
	badDHCP.Network.DVRPort = DVRPortConfig{
		Enabled:   true,
		Interface: "enp2s0",
		LocalCIDR: "10.72.16.1/24",
		DHCP:      true,
	}
	if err := badDHCP.Validate(); err == nil || !strings.Contains(err.Error(), "outside") {
		t.Errorf("expected subnet mismatch error, got: %v", err)
	}
}

