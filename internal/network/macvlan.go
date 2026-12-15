package network

import (
	"fmt"
	"net"
	"os"
	"os/exec"
	"strconv"
	"strings"

	"github.com/BenSR/CameraSplit/internal/config"
)

const (
	// RoutingTableBase is the first Linux policy routing table ID used for virtual cameras (201..264).
	RoutingTableBase = 200
	// RulePriorityBase is the starting ip rule priority for per-camera source routing.
	RulePriorityBase = 1000
)

// InterfaceSpec describes one Linux MacVLAN virtual NIC for a DVR channel.
type InterfaceSpec struct {
	ChannelID    int    `json:"channel_id"`
	CameraName   string `json:"camera_name"`
	Name         string `json:"interface_name"` // e.g. cs_cam01 (<=15 chars for Linux IFNAMSIZ)
	Parent       string `json:"parent"`
	MAC          string `json:"mac"`
	IP           string `json:"ip"`
	PrefixLen    int    `json:"prefix_len"`
	SubnetCIDR   string `json:"subnet_cidr"`
	Gateway      string `json:"gateway"`
	RoutingTable int    `json:"routing_table"`
	RulePriority int    `json:"rule_priority"`
}

// InterfaceStatus represents the live OS state of a channel's MacVLAN interface.
type InterfaceStatus struct {
	Spec      InterfaceSpec `json:"spec"`
	Exists    bool          `json:"exists"`
	Up        bool          `json:"up"`
	ActualMAC string        `json:"actual_mac,omitempty"`
	ActualIPs []string      `json:"actual_ips,omitempty"`
	Healthy   bool          `json:"healthy"`
	Issue     string        `json:"issue,omitempty"`
}

// InterfaceName returns the Linux-safe (<=15 char) virtual interface name for a channel.
func InterfaceName(channelID int) string {
	return fmt.Sprintf("cs_cam%02d", channelID)
}

// BuildSpecs computes the MacVLAN interface specifications for all enabled channels in cfg.
func BuildSpecs(cfg *config.Config) ([]InterfaceSpec, error) {
	parent := strings.TrimSpace(cfg.Network.Interface)
	if parent == "" {
		parent = DetectDefaultInterface()
	}
	if parent == "" {
		return nil, fmt.Errorf("could not detect parent Ethernet interface; set network.interface (e.g. eth0 or eno1)")
	}

	subnetCIDR := strings.TrimSpace(cfg.Network.MacVLAN.Subnet)
	prefixLen := 24
	if subnetCIDR != "" {
		_, ipNet, err := net.ParseCIDR(subnetCIDR)
		if err != nil {
			return nil, fmt.Errorf("invalid network.macvlan.subnet %q: %w", subnetCIDR, err)
		}
		ones, _ := ipNet.Mask.Size()
		prefixLen = ones
		subnetCIDR = ipNet.String()
	}

	gateway := strings.TrimSpace(cfg.Network.MacVLAN.Gateway)
	specs := make([]InterfaceSpec, 0, len(cfg.Channels))

	for _, ch := range cfg.Channels {
		if !ch.Enabled {
			continue
		}
		if ch.BindIP == "" {
			return nil, fmt.Errorf("channel %d (%s) has no bind_ip; set network.macvlan.ip_start or per-channel bind_ip", ch.ID, ch.Name)
		}
		ip := net.ParseIP(ch.BindIP).To4()
		if ip == nil {
			return nil, fmt.Errorf("channel %d has invalid IPv4 bind_ip %q", ch.ID, ch.BindIP)
		}

		chSubnet := subnetCIDR
		if chSubnet == "" {
			mask := net.CIDRMask(prefixLen, 32)
			chSubnet = (&net.IPNet{IP: ip.Mask(mask), Mask: mask}).String()
		}

		specs = append(specs, InterfaceSpec{
			ChannelID:    ch.ID,
			CameraName:   ch.Name,
			Name:         InterfaceName(ch.ID),
			Parent:       parent,
			MAC:          strings.ToLower(ch.MAC),
			IP:           ip.String(),
			PrefixLen:    prefixLen,
			SubnetCIDR:   chSubnet,
			Gateway:      gateway,
			RoutingTable: RoutingTableBase + ch.ID,
			RulePriority: RulePriorityBase + ch.ID,
		})
	}
	return specs, nil
}

// GenerateSetupScript generates an idempotent shell script that configures native Linux MacVLAN
// interfaces, ARP isolation sysctls, and per-camera source policy routing on bare-metal x86_64 Linux.
func GenerateSetupScript(cfg *config.Config) (string, error) {
	specs, err := BuildSpecs(cfg)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	b.WriteString("#!/usr/bin/env bash\n")
	b.WriteString("set -euo pipefail\n\n")
	b.WriteString("# CameraSplit Native Linux MacVLAN Setup\n")
	b.WriteString("# Gives each virtual ONVIF camera its own L2 MAC, LAN IP, ARP isolation, and source policy routing.\n\n")
	b.WriteString("# 1. Prevent Linux ARP flux (critical so UniFi Protect sees 16 distinct MACs)\n")
	b.WriteString("sysctl -w net.ipv4.conf.all.arp_ignore=1 >/dev/null\n")
	b.WriteString("sysctl -w net.ipv4.conf.all.arp_announce=2 >/dev/null\n")
	b.WriteString("sysctl -w net.ipv4.conf.all.rp_filter=2 >/dev/null\n\n")

	for _, s := range specs {
		b.WriteString(fmt.Sprintf("# Channel %02d: %s (%s @ %s)\n", s.ChannelID, s.CameraName, s.IP, s.MAC))
		b.WriteString(fmt.Sprintf("ip link del %s 2>/dev/null || true\n", s.Name))
		b.WriteString(fmt.Sprintf("ip link add %s link %s address %s type macvlan mode bridge\n", s.Name, s.Parent, s.MAC))
		b.WriteString(fmt.Sprintf("sysctl -w net.ipv4.conf.%s.arp_ignore=1 >/dev/null\n", s.Name))
		b.WriteString(fmt.Sprintf("sysctl -w net.ipv4.conf.%s.arp_announce=2 >/dev/null\n", s.Name))
		b.WriteString(fmt.Sprintf("sysctl -w net.ipv4.conf.%s.rp_filter=2 >/dev/null\n", s.Name))
		b.WriteString(fmt.Sprintf("ip addr add %s/%d dev %s\n", s.IP, s.PrefixLen, s.Name))
		b.WriteString(fmt.Sprintf("ip link set %s up\n", s.Name))
		b.WriteString(fmt.Sprintf("ip route flush table %d 2>/dev/null || true\n", s.RoutingTable))
		b.WriteString(fmt.Sprintf("ip route replace %s dev %s src %s table %d\n", s.SubnetCIDR, s.Name, s.IP, s.RoutingTable))
		if s.Gateway != "" {
			b.WriteString(fmt.Sprintf("ip route replace default via %s dev %s table %d\n", s.Gateway, s.Name, s.RoutingTable))
		}
		b.WriteString(fmt.Sprintf("while ip rule del pref %d 2>/dev/null; do :; done\n", s.RulePriority))
		b.WriteString(fmt.Sprintf("ip rule add from %s/32 table %d pref %d\n\n", s.IP, s.RoutingTable, s.RulePriority))
	}
	b.WriteString("echo \"CameraSplit MacVLAN setup complete.\"\n")
	return b.String(), nil
}

// GenerateTeardownScript creates a clean shell script removing all CameraSplit MacVLAN interfaces and policy routes.
func GenerateTeardownScript(cfg *config.Config) string {
	var b strings.Builder
	b.WriteString("#!/usr/bin/env bash\n")
	b.WriteString("set -euo pipefail\n\n")
	b.WriteString("# CameraSplit Native Linux MacVLAN Teardown\n")
	for _, ch := range cfg.Channels {
		name := InterfaceName(ch.ID)
		table := RoutingTableBase + ch.ID
		prio := RulePriorityBase + ch.ID
		b.WriteString(fmt.Sprintf("while ip rule del pref %d 2>/dev/null; do :; done\n", prio))
		b.WriteString(fmt.Sprintf("ip route flush table %d 2>/dev/null || true\n", table))
		b.WriteString(fmt.Sprintf("ip link del %s 2>/dev/null || true\n", name))
	}
	b.WriteString("echo \"CameraSplit MacVLAN teardown complete.\"\n")
	return b.String()
}

// ApplySetup executes the Linux ip/sysctl commands directly to bring up all MacVLAN interfaces.
// Requires root or CAP_NET_ADMIN.
func ApplySetup(cfg *config.Config) error {
	script, err := GenerateSetupScript(cfg)
	if err != nil {
		return err
	}
	cmd := exec.Command("bash", "-c", script)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("macvlan setup failed (%v): %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

// ApplyTeardown removes all CameraSplit MacVLAN interfaces and policy routing rules.
func ApplyTeardown(cfg *config.Config) error {
	script := GenerateTeardownScript(cfg)
	cmd := exec.Command("bash", "-c", script)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("macvlan teardown failed (%v): %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

// CheckStatus inspects the host's live Linux network interfaces against the expected MacVLAN specs.
func CheckStatus(cfg *config.Config) ([]InterfaceStatus, error) {
	specs, err := BuildSpecs(cfg)
	if err != nil {
		return nil, err
	}

	ifaces, err := net.Interfaces()
	if err != nil {
		return nil, err
	}
	byName := make(map[string]net.Interface, len(ifaces))
	for _, iface := range ifaces {
		byName[iface.Name] = iface
	}

	out := make([]InterfaceStatus, 0, len(specs))
	for _, s := range specs {
		st := InterfaceStatus{Spec: s}
		iface, ok := byName[s.Name]
		if !ok {
			st.Issue = "interface not created (run: sudo camerasplit net setup)"
			out = append(out, st)
			continue
		}
		st.Exists = true
		st.Up = iface.Flags&net.FlagUp != 0
		st.ActualMAC = strings.ToLower(iface.HardwareAddr.String())

		addrs, _ := iface.Addrs()
		hasIP := false
		for _, a := range addrs {
			if ipNet, ok := a.(*net.IPNet); ok {
				if v4 := ipNet.IP.To4(); v4 != nil {
					st.ActualIPs = append(st.ActualIPs, v4.String())
					if v4.String() == s.IP {
						hasIP = true
					}
				}
			}
		}

		switch {
		case !st.Up:
			st.Issue = "interface is DOWN"
		case st.ActualMAC != s.MAC:
			st.Issue = fmt.Sprintf("MAC mismatch: got %s, want %s", st.ActualMAC, s.MAC)
		case !hasIP:
			st.Issue = fmt.Sprintf("expected IP %s not assigned", s.IP)
		default:
			st.Healthy = true
		}
		out = append(out, st)
	}
	return out, nil
}

// DetectDefaultInterface finds the primary non-loopback UP Ethernet interface on this Linux host.
func DetectDefaultInterface() string {
	// Prefer reading `ip route show default` on Linux
	if out, err := exec.Command("ip", "-4", "route", "show", "default").Output(); err == nil {
		fields := strings.Fields(string(out))
		for i := 0; i < len(fields)-1; i++ {
			if fields[i] == "dev" {
				return fields[i+1]
			}
		}
	}

	ifaces, err := net.Interfaces()
	if err != nil {
		return ""
	}
	for _, iface := range ifaces {
		if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagLoopback != 0 {
			continue
		}
		if strings.HasPrefix(iface.Name, "cs_cam") || strings.HasPrefix(iface.Name, "veth") || strings.HasPrefix(iface.Name, "br-") {
			continue
		}
		addrs, err := iface.Addrs()
		if err != nil {
			continue
		}
		for _, a := range addrs {
			if ipNet, ok := a.(*net.IPNet); ok && ipNet.IP.To4() != nil {
				return iface.Name
			}
		}
	}
	return ""
}

// GenerateSystemdUnit produces a clean, hardened systemd unit file for bare-metal x86_64 Linux.
func GenerateSystemdUnit(binaryPath, configPath string, withMacVLAN bool) string {
	if binaryPath == "" {
		binaryPath = "/usr/local/bin/camerasplit"
	}
	if configPath == "" {
		configPath = "/etc/camerasplit/camerasplit.yaml"
	}

	var b strings.Builder
	b.WriteString("[Unit]\n")
	b.WriteString("Description=CameraSplit - Hikvision DS-7216HUHI-K2 to UniFi Protect ONVIF Splitter\n")
	b.WriteString("After=network-online.target\n")
	b.WriteString("Wants=network-online.target\n\n")

	b.WriteString("[Service]\n")
	b.WriteString("Type=simple\n")
	if withMacVLAN {
		b.WriteString(fmt.Sprintf("ExecStartPre=%s net setup --config %s\n", binaryPath, configPath))
	}
	b.WriteString(fmt.Sprintf("ExecStart=%s serve --config %s\n", binaryPath, configPath))
	b.WriteString("ExecReload=/bin/kill -HUP $MAINPID\n")
	if withMacVLAN {
		b.WriteString(fmt.Sprintf("ExecStopPost=-%s net teardown --config %s\n", binaryPath, configPath))
	}
	b.WriteString("Restart=always\n")
	b.WriteString("RestartSec=5\n")
	b.WriteString("LimitNOFILE=65536\n")
	b.WriteString("# Allow binding privileged ports (<1024) and managing MacVLAN if enabled\n")
	b.WriteString("AmbientCapabilities=CAP_NET_BIND_SERVICE CAP_NET_ADMIN\n")
	b.WriteString("CapabilityBoundingSet=CAP_NET_BIND_SERVICE CAP_NET_ADMIN\n\n")

	b.WriteString("[Install]\n")
	b.WriteString("WantedBy=multi-user.target\n")
	return b.String()
}

// ListHostInterfaces returns available non-loopback IPv4 host interfaces for the UI/CLI wizard.
func ListHostInterfaces() []map[string]string {
	ifaces, err := net.Interfaces()
	if err != nil {
		return nil
	}
	var result []map[string]string
	for _, iface := range ifaces {
		if iface.Flags&net.FlagLoopback != 0 || strings.HasPrefix(iface.Name, "cs_cam") {
			continue
		}
		addrs, _ := iface.Addrs()
		for _, a := range addrs {
			if ipNet, ok := a.(*net.IPNet); ok {
				if v4 := ipNet.IP.To4(); v4 != nil {
					ones, _ := ipNet.Mask.Size()
					result = append(result, map[string]string{
						"name":   iface.Name,
						"ip":     v4.String(),
						"cidr":   v4.String() + "/" + strconv.Itoa(ones),
						"subnet": (&net.IPNet{IP: v4.Mask(ipNet.Mask), Mask: ipNet.Mask}).String(),
						"mac":    iface.HardwareAddr.String(),
					})
					break
				}
			}
		}
	}
	return result
}

// DetectDefaultGateway returns the host's default IPv4 gateway (e.g. "192.168.1.1") via `ip -4 route show default`.
func DetectDefaultGateway() string {
	if out, err := exec.Command("ip", "-4", "route", "show", "default").Output(); err == nil {
		fields := strings.Fields(string(out))
		for i := 0; i < len(fields)-1; i++ {
			if fields[i] == "via" && net.ParseIP(fields[i+1]) != nil {
				return fields[i+1]
			}
		}
	}
	return ""
}

// SuggestMacVLANStartIP picks a sensible starting IP for 16 virtual cameras inside subnetCIDR
// (e.g. .201 for a /24 or larger, or +20 inside smaller subnets).
func SuggestMacVLANStartIP(subnetCIDR string) string {
	_, ipNet, err := net.ParseCIDR(strings.TrimSpace(subnetCIDR))
	if err != nil {
		return "192.168.1.201"
	}
	base := ipNet.IP.To4()
	if base == nil {
		return "192.168.1.201"
	}
	ones, bits := ipNet.Mask.Size()
	hostBits := bits - ones
	if hostBits >= 8 {
		return fmt.Sprintf("%d.%d.%d.201", base[0], base[1], base[2])
	}
	ip := make(net.IP, 4)
	copy(ip, base)
	ip[3] += 10
	return ip.String()
}

// InstallSystemdService writes /etc/systemd/system/camerasplit.service, reloads systemd,
// enables the unit on boot, and restarts it. Requires root.
func InstallSystemdService(binaryPath, configPath string, withMacVLAN bool) error {
	unit := GenerateSystemdUnit(binaryPath, configPath, withMacVLAN)
	if err := writeSystemdUnitFile("/etc/systemd/system/camerasplit.service", unit); err != nil {
		return err
	}
	for _, args := range [][]string{
		{"daemon-reload"},
		{"enable", "camerasplit.service"},
		{"restart", "camerasplit.service"},
	} {
		cmd := exec.Command("systemctl", args...)
		if out, err := cmd.CombinedOutput(); err != nil {
			return fmt.Errorf("systemctl %s failed (%v): %s", strings.Join(args, " "), err, strings.TrimSpace(string(out)))
		}
	}
	return nil
}

func writeSystemdUnitFile(path, content string) error {
	return os.WriteFile(path, []byte(content), 0o644)
}


