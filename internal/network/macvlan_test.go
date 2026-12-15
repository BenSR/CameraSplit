package network

import (
	"strings"
	"testing"

	"github.com/BenSR/CameraSplit/internal/config"
)

func TestMacVLANSpecsAndScripts(t *testing.T) {
	cfg := config.DefaultDS7216Config("192.168.1.64", "admin", "pw", 16)
	cfg.Network.Mode = config.NetworkModeMacVLAN
	cfg.Network.Interface = "eno1"
	cfg.Network.MacVLAN = config.MacVLANConfig{
		Subnet:  "192.168.1.0/24",
		Gateway: "192.168.1.1",
		IPStart: "192.168.1.201",
	}
	for i := range cfg.Channels {
		cfg.Channels[i].BindIP = ""
		cfg.Channels[i].ONVIFPort = 8000
		cfg.Channels[i].RTSPPort = 8554
	}
	cfg.ApplyDefaults()
	if err := cfg.Validate(); err != nil {
		t.Fatalf("config invalid: %v", err)
	}

	specs, err := BuildSpecs(cfg)
	if err != nil {
		t.Fatalf("BuildSpecs failed: %v", err)
	}
	if len(specs) != 16 {
		t.Fatalf("expected 16 specs, got %d", len(specs))
	}
	if specs[0].Name != "cs_cam01" || specs[0].IP != "192.168.1.201" || specs[0].RoutingTable != 201 {
		t.Errorf("spec[0] unexpected: %+v", specs[0])
	}
	if specs[15].Name != "cs_cam16" || specs[15].IP != "192.168.1.216" || specs[15].RoutingTable != 216 {
		t.Errorf("spec[15] unexpected: %+v", specs[15])
	}

	setupScript, err := GenerateSetupScript(cfg)
	if err != nil {
		t.Fatalf("GenerateSetupScript failed: %v", err)
	}
	for _, want := range []string{
		"net.ipv4.conf.all.arp_ignore=1",
		"net.ipv4.conf.all.arp_announce=2",
		"ip link add cs_cam01 link eno1 address 02:c5:72:16:00:01 type macvlan mode bridge",
		"ip addr add 192.168.1.201/24 dev cs_cam01",
		"ip route replace 192.168.1.0/24 dev cs_cam01 src 192.168.1.201 table 201",
		"ip rule add from 192.168.1.201/32 table 201 pref 1001",
		"ip link add cs_cam16 link eno1 address 02:c5:72:16:00:10 type macvlan mode bridge",
	} {
		if !strings.Contains(setupScript, want) {
			t.Errorf("setup script missing %q", want)
		}
	}

	teardown := GenerateTeardownScript(cfg)
	if !strings.Contains(teardown, "ip link del cs_cam16") || !strings.Contains(teardown, "ip route flush table 216") {
		t.Errorf("teardown script missing expected cleanup commands: %s", teardown)
	}

	unit := GenerateSystemdUnit("/usr/local/bin/camerasplit", "/etc/camerasplit/camerasplit.yaml", true)
	if !strings.Contains(unit, "ExecStartPre=/usr/local/bin/camerasplit net setup") ||
		!strings.Contains(unit, "ExecStart=/usr/local/bin/camerasplit serve") ||
		!strings.Contains(unit, "CAP_NET_ADMIN") {
		t.Errorf("systemd unit unexpected: %s", unit)
	}
}
