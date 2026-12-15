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
	if specs[0].Name != "cs_cam01" || specs[0].IP != "192.168.1.201" || specs[0].RoutingTable != 1001 {
		t.Errorf("spec[0] unexpected: %+v", specs[0])
	}
	if specs[15].Name != "cs_cam16" || specs[15].IP != "192.168.1.216" || specs[15].RoutingTable != 1016 {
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
		"ip route replace 192.168.1.0/24 dev cs_cam01 src 192.168.1.201 table 1001",
		"ip rule add from 192.168.1.201/32 table 1001 pref 1001",
		"ip link add cs_cam16 link eno1 address 02:c5:72:16:00:10 type macvlan mode bridge",
	} {
		if !strings.Contains(setupScript, want) {
			t.Errorf("setup script missing %q", want)
		}
	}

	teardown := GenerateTeardownScript(cfg)
	if !strings.Contains(teardown, "ip link del cs_cam16") || !strings.Contains(teardown, "ip route flush table 1016") {
		t.Errorf("teardown script missing expected cleanup commands: %s", teardown)
	}

	// Verify SuggestMacVLANStartIP adapts cleanly for 64 cameras on a /24 (won't overflow .254)
	if got := SuggestMacVLANStartIP("192.168.1.0/24", 16); got != "192.168.1.201" {
		t.Errorf("SuggestMacVLANStartIP(16) = %s, want 192.168.1.201", got)
	}
	if got := SuggestMacVLANStartIP("192.168.1.0/24", 64); got == "192.168.1.201" {
		t.Errorf("SuggestMacVLANStartIP(64) should not start at .201 (would overflow /24), got %s", got)
	}

	unit := GenerateSystemdUnit("/usr/local/bin/camerasplit", "/etc/camerasplit/camerasplit.yaml", true)
	if !strings.Contains(unit, "ExecStartPre=/usr/local/bin/camerasplit net setup") ||
		!strings.Contains(unit, "ExecStart=/usr/local/bin/camerasplit serve") ||
		!strings.Contains(unit, "CAP_NET_ADMIN") ||
		!strings.Contains(unit, "CAP_NET_RAW") {
		t.Errorf("systemd unit unexpected: %s", unit)
	}
}

func TestDualNICDVRPortAndVLANScript(t *testing.T) {
	cfg := config.DefaultDS7216Config("192.168.1.64", "admin", "pw", 4)
	cfg.Network.Mode = config.NetworkModeMacVLAN
	cfg.Network.Interface = "enp1s0"
	cfg.Network.VLANID = 20
	cfg.Network.MacVLAN = config.MacVLANConfig{
		Subnet:  "192.168.20.0/24",
		Gateway: "192.168.20.1",
		IPStart: "192.168.20.201",
	}
	cfg.Network.DVRPort = config.DVRPortConfig{
		Enabled:       true,
		Interface:     "enp2s0",
		VLANID:        50,
		LocalCIDR:     "192.168.1.254/32",
		HostRouteOnly: true,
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

	script, err := GenerateSetupScript(cfg)
	if err != nil {
		t.Fatalf("GenerateSetupScript failed: %v", err)
	}
	for _, want := range []string{
		"modprobe 8021q",
		"ip link add link enp2s0 name enp2s0.50 type vlan id 50",
		"sysctl -w net.ipv4.conf.enp2s0/50.arp_ignore=1",
		"ip addr replace 192.168.1.254/32 dev enp2s0.50",
		"ip route replace 192.168.1.64/32 dev enp2s0.50 src 192.168.1.254",
		"ip link add link enp1s0 name enp1s0.20 type vlan id 20",
		"ip link add cs_cam01 link enp1s0.20 address 02:c5:72:16:00:01 type macvlan mode bridge",
	} {
		if !strings.Contains(script, want) {
			t.Errorf("setup script missing %q\nGot:\n%s", want, script)
		}
	}

	teardown := GenerateTeardownScript(cfg)
	if !strings.Contains(teardown, "ip route del 192.168.1.64/32 dev enp2s0.50") ||
		!strings.Contains(teardown, "ip link del enp2s0.50") {
		t.Errorf("teardown script missing DVR VLAN/host-route cleanup: %s", teardown)
	}
}

func TestDVRPortOnlyScriptNeverTouchesMacVLANOrUplink(t *testing.T) {
	cfg := config.DefaultDS7216Config("10.72.16.10", "admin", "pw", 4)
	cfg.Network.Mode = config.NetworkModeMacVLAN
	cfg.Network.Interface = "enp1s0"
	cfg.Network.VLANID = 20
	cfg.Network.MacVLAN = config.MacVLANConfig{
		Subnet:  "192.168.20.0/24",
		Gateway: "192.168.20.1",
		IPStart: "192.168.20.201",
	}
	cfg.Network.DVRPort = config.DVRPortConfig{
		Enabled:   true,
		Interface: "enp2s0",
		LocalCIDR: "10.72.16.1/24",
		DHCP:      true,
	}
	cfg.ApplyDefaults()

	dvrOnly, err := GenerateDVRPortSetupScript(cfg)
	if err != nil {
		t.Fatalf("GenerateDVRPortSetupScript failed: %v", err)
	}
	if !strings.Contains(dvrOnly, "ip addr replace 10.72.16.1/24 dev enp2s0") {
		t.Errorf("DVR-only script missing enp2s0 IP setup: %s", dvrOnly)
	}
	if strings.Contains(dvrOnly, "cs_cam") || strings.Contains(dvrOnly, "enp1s0") {
		t.Errorf("DVR-only pre-setup script must NOT touch uplink enp1s0 or MacVLANs: %s", dvrOnly)
	}
}

func TestDedicatedCameraNICUntaggedBringUp(t *testing.T) {
	// Appliance topology: enp1s0 = Management (normal DHCP, never touched),
	// enp2s0 = Dedicated Camera Traffic NIC to switch/UDM (untagged Camera VLAN 192.168.20.0/24).
	cfg := config.DefaultDS7216Config("192.168.1.64", "admin", "pw", 4)
	cfg.Network.Mode = config.NetworkModeMacVLAN
	cfg.Network.Interface = "enp2s0"
	cfg.Network.VLANID = 0
	cfg.Network.MacVLAN = config.MacVLANConfig{
		Subnet:  "192.168.20.0/24",
		Gateway: "192.168.20.1",
		IPStart: "192.168.20.201",
	}
	for i := range cfg.Channels {
		cfg.Channels[i].BindIP = ""
		cfg.Channels[i].ONVIFPort = 8000
		cfg.Channels[i].RTSPPort = 8554
	}
	cfg.ApplyDefaults()

	script, err := GenerateSetupScript(cfg)
	if err != nil {
		t.Fatalf("GenerateSetupScript failed: %v", err)
	}
	for _, want := range []string{
		"ip link set enp2s0 up",
		"sysctl -w net.ipv4.conf.enp2s0.arp_ignore=1",
		"sysctl -w net.ipv4.conf.enp2s0.arp_announce=2",
		"ip link add cs_cam01 link enp2s0 address 02:c5:72:16:00:01 type macvlan mode bridge",
	} {
		if !strings.Contains(script, want) {
			t.Errorf("setup script missing %q\nGot:\n%s", want, script)
		}
	}
	if strings.Contains(script, "ip addr flush dev enp2s0") || strings.Contains(script, "enp1s0") {
		t.Errorf("script must never flush camera/management IP or touch enp1s0:\n%s", script)
	}
}

func TestProcAncestorSSHParsing(t *testing.T) {
	env := []byte("HOME=/home/user\x00SSH_CONNECTION=192.168.0.40 57271 192.168.0.90 22\x00SHELL=/bin/bash\x00")
	if got := extractEnvVar(env, "SSH_CONNECTION"); got != "192.168.0.40 57271 192.168.0.90 22" {
		t.Errorf("extractEnvVar got %q", got)
	}
	stat := "2045 (sudo (rs)) S 1821 2045 1821 34816 2045 4194304"
	if ppid := parsePPIDFromProcStat(stat); ppid != 1821 {
		t.Errorf("parsePPIDFromProcStat got %d, want 1821", ppid)
	}
}


