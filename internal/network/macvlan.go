package network

import (
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/BenSR/CameraSplit/internal/config"
)

const (
	// RoutingTableBase is the first Linux policy routing table ID used for virtual cameras (1001..1256),
	// safely avoiding Linux reserved routing tables 253 (default), 254 (main), and 255 (local).
	RoutingTableBase = 1000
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
	if cfg.Network.Mode != config.NetworkModeMacVLAN {
		return nil, nil
	}
	parent := cfg.Network.EffectiveUplinkInterface()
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

// GenerateSetupScript generates an idempotent shell script that configures:
// 1. Optional dedicated DVR proxy NIC (and optional 802.1Q VLAN / conflict-free /32 host route)
// 2. Optional 802.1Q VLAN sub-interface on the UDM/UniFi uplink NIC
// 3. Native Linux MacVLAN virtual camera interfaces, ARP isolation sysctls, and source policy routing
func GenerateSetupScript(cfg *config.Config) (string, error) {
	specs, err := BuildSpecs(cfg)
	if err != nil {
		return "", err
	}

	var b strings.Builder
	b.WriteString("#!/usr/bin/env bash\n")
	b.WriteString("set -euo pipefail\n\n")
	b.WriteString("# CameraSplit Native Linux Network Setup (Bare-Metal x86_64)\n")
	b.WriteString("# Configures optional DVR proxy port, 802.1Q VLANs, ARP isolation, and MacVLAN cameras.\n\n")

	if cfg.Network.VLANID > 0 || (cfg.Network.DVRPort.Enabled && cfg.Network.DVRPort.VLANID > 0) {
		b.WriteString("# Load 802.1Q VLAN kernel module\n")
		b.WriteString("modprobe 8021q 2>/dev/null || true\n\n")
	}

	b.WriteString("# Prevent Linux ARP flux across NICs/MacVLANs and keep DVR isolated (no L3 forwarding)\n")
	b.WriteString("sysctl -w net.ipv4.conf.all.arp_ignore=1 >/dev/null\n")
	b.WriteString("sysctl -w net.ipv4.conf.all.arp_announce=2 >/dev/null\n")
	b.WriteString("sysctl -w net.ipv4.conf.all.rp_filter=2 >/dev/null\n\n")

	// 1. Optional Dedicated DVR Proxy Port (direct cable / isolated VLAN to Hikvision DVR)
	if cfg.Network.DVRPort.Enabled {
		dp := cfg.Network.DVRPort
		phys := strings.TrimSpace(dp.Interface)
		eff := dp.EffectiveInterface()
		localIP, _, err := net.ParseCIDR(strings.TrimSpace(dp.LocalCIDR))
		if err != nil || localIP.To4() == nil {
			return "", fmt.Errorf("invalid network.dvr_port.local_cidr %q", dp.LocalCIDR)
		}

		b.WriteString(fmt.Sprintf("# Dedicated Hikvision DVR Proxy Port (%s -> %s)\n", eff, cfg.DVR.Host))
		b.WriteString(fmt.Sprintf("ip link set %s up\n", phys))
		if dp.VLANID > 0 {
			b.WriteString(fmt.Sprintf("if ! ip link show %s >/dev/null 2>&1; then\n", eff))
			b.WriteString(fmt.Sprintf("  ip link add link %s name %s type vlan id %d\n", phys, eff, dp.VLANID))
			b.WriteString("fi\n")
			b.WriteString(fmt.Sprintf("ip link set %s up\n", eff))
		}
		b.WriteString(fmt.Sprintf("sysctl -w net.ipv4.conf.%s.arp_ignore=1 >/dev/null\n", sysctlIface(eff)))
		b.WriteString(fmt.Sprintf("sysctl -w net.ipv4.conf.%s.arp_announce=2 >/dev/null\n", sysctlIface(eff)))
		b.WriteString(fmt.Sprintf("sysctl -w net.ipv4.conf.%s.rp_filter=2 >/dev/null\n", sysctlIface(eff)))

		if dp.HostRouteOnly {
			// Assign /32 on DVR NIC + explicit /32 route to DVR IP so it NEVER collides with UDM's LAN subnet
			b.WriteString(fmt.Sprintf("ip addr flush dev %s scope global 2>/dev/null || true\n", eff))
			b.WriteString(fmt.Sprintf("ip addr replace %s/32 dev %s\n", localIP.To4().String(), eff))
			if dvrIP := net.ParseIP(strings.TrimSpace(cfg.DVR.Host)).To4(); dvrIP != nil {
				b.WriteString(fmt.Sprintf("ip route replace %s/32 dev %s src %s\n", dvrIP.String(), eff, localIP.To4().String()))
			}
		} else {
			b.WriteString(fmt.Sprintf("ip addr flush dev %s scope global 2>/dev/null || true\n", eff))
			b.WriteString(fmt.Sprintf("ip addr replace %s dev %s\n", strings.TrimSpace(dp.LocalCIDR), eff))
		}
		b.WriteString("\n")
	}

	// 2. Ensure the UDM/UniFi camera uplink NIC is administratively UP (important when using
	// a dedicated unaddressed camera NIC alongside a separate Management DHCP NIC).
	// Never flush its IP so shared-NIC setups keep their Management DHCP address untouched.
	if len(specs) > 0 || cfg.Network.VLANID > 0 {
		phys := strings.TrimSpace(cfg.Network.Interface)
		if phys == "" && len(specs) > 0 {
			phys = specs[0].Parent
		}
		if phys != "" {
			b.WriteString(fmt.Sprintf("# Camera traffic uplink NIC (%s — never flushed; preserves Management DHCP if shared)\n", phys))
			b.WriteString(fmt.Sprintf("ip link set %s up\n", phys))
			b.WriteString(fmt.Sprintf("sysctl -w net.ipv4.conf.%s.arp_ignore=1 >/dev/null\n", sysctlIface(phys)))
			b.WriteString(fmt.Sprintf("sysctl -w net.ipv4.conf.%s.arp_announce=2 >/dev/null\n", sysctlIface(phys)))
			b.WriteString(fmt.Sprintf("sysctl -w net.ipv4.conf.%s.rp_filter=2 >/dev/null\n", sysctlIface(phys)))
			if cfg.Network.VLANID > 0 {
				eff := cfg.Network.EffectiveUplinkInterface()
				b.WriteString(fmt.Sprintf("if ! ip link show %s >/dev/null 2>&1; then\n", eff))
				b.WriteString(fmt.Sprintf("  ip link add link %s name %s type vlan id %d\n", phys, eff, cfg.Network.VLANID))
				b.WriteString("fi\n")
				b.WriteString(fmt.Sprintf("ip link set %s up\n", eff))
				b.WriteString(fmt.Sprintf("sysctl -w net.ipv4.conf.%s.arp_ignore=1 >/dev/null\n", sysctlIface(eff)))
				b.WriteString(fmt.Sprintf("sysctl -w net.ipv4.conf.%s.arp_announce=2 >/dev/null\n", sysctlIface(eff)))
				b.WriteString(fmt.Sprintf("sysctl -w net.ipv4.conf.%s.rp_filter=2 >/dev/null\n", sysctlIface(eff)))
			}
			b.WriteString("\n")
		}
	}

	// 3. Per-Camera MacVLAN Virtual Interfaces (in macvlan mode)
	for _, s := range specs {
		b.WriteString(fmt.Sprintf("# Channel %02d: %s (%s @ %s)\n", s.ChannelID, s.CameraName, s.IP, s.MAC))
		b.WriteString(fmt.Sprintf("ip link del %s 2>/dev/null || true\n", s.Name))
		b.WriteString(fmt.Sprintf("ip link add %s link %s address %s type macvlan mode bridge\n", s.Name, s.Parent, s.MAC))
		b.WriteString(fmt.Sprintf("sysctl -w net.ipv4.conf.%s.arp_ignore=1 >/dev/null\n", sysctlIface(s.Name)))
		b.WriteString(fmt.Sprintf("sysctl -w net.ipv4.conf.%s.arp_announce=2 >/dev/null\n", sysctlIface(s.Name)))
		b.WriteString(fmt.Sprintf("sysctl -w net.ipv4.conf.%s.rp_filter=2 >/dev/null\n", sysctlIface(s.Name)))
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

	b.WriteString("echo \"CameraSplit network setup complete.\"\n")
	return b.String(), nil
}

// GenerateTeardownScript creates a clean shell script removing CameraSplit MacVLAN interfaces,
// policy routes, and DVR proxy port host routes / VLAN sub-interfaces.
func GenerateTeardownScript(cfg *config.Config) string {
	var b strings.Builder
	b.WriteString("#!/usr/bin/env bash\n")
	b.WriteString("set -euo pipefail\n\n")
	b.WriteString("# CameraSplit Native Linux Network Teardown\n")
	for _, ch := range cfg.Channels {
		name := InterfaceName(ch.ID)
		table := RoutingTableBase + ch.ID
		prio := RulePriorityBase + ch.ID
		b.WriteString(fmt.Sprintf("while ip rule del pref %d 2>/dev/null; do :; done\n", prio))
		b.WriteString(fmt.Sprintf("ip route flush table %d 2>/dev/null || true\n", table))
		b.WriteString(fmt.Sprintf("ip link del %s 2>/dev/null || true\n", name))
	}
	if cfg.Network.DVRPort.Enabled {
		dp := cfg.Network.DVRPort
		eff := dp.EffectiveInterface()
		if dp.HostRouteOnly {
			if dvrIP := net.ParseIP(strings.TrimSpace(cfg.DVR.Host)).To4(); dvrIP != nil {
				b.WriteString(fmt.Sprintf("ip route del %s/32 dev %s 2>/dev/null || true\n", dvrIP.String(), eff))
			}
		}
		if dp.VLANID > 0 {
			b.WriteString(fmt.Sprintf("ip link del %s 2>/dev/null || true\n", eff))
		}
	}
	b.WriteString("echo \"CameraSplit network teardown complete.\"\n")
	return b.String()
}

// sysctlIface converts interface names with dots (like enp2s0.50) to Linux sysctl slash notation (enp2s0/50).
func sysctlIface(name string) string {
	return strings.ReplaceAll(name, ".", "/")
}

// ApplySetup executes the Linux ip/sysctl commands directly to bring up DVR port, VLANs, and MacVLAN interfaces.
// Requires root or CAP_NET_ADMIN. Refuses to flush the interface carrying an active SSH session.
func ApplySetup(cfg *config.Config) error {
	if err := ValidateSafeDVRPort(cfg); err != nil {
		return err
	}
	script, err := GenerateSetupScript(cfg)
	if err != nil {
		return err
	}
	cmd := exec.Command("bash", "-c", script)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("network setup failed (%v): %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

// GenerateDVRPortSetupScript produces a minimal script that configures ONLY the dedicated
// Hikvision DVR proxy NIC (never touching the UDM uplink or MacVLANs yet).
// Used during pre-setup so live DVR ISAPI auto-discovery works over the dedicated NIC immediately.
func GenerateDVRPortSetupScript(cfg *config.Config) (string, error) {
	if !cfg.Network.DVRPort.Enabled {
		return "", nil
	}
	tmp := *cfg
	tmp.Network.Mode = config.NetworkModeMultiPort
	tmp.Network.VLANID = 0
	return GenerateSetupScript(&tmp)
}

// ApplyDVRPortOnly brings up ONLY the dedicated Hikvision DVR proxy port NIC (SSH-safe).
func ApplyDVRPortOnly(cfg *config.Config) error {
	if !cfg.Network.DVRPort.Enabled {
		return nil
	}
	if err := ValidateSafeDVRPort(cfg); err != nil {
		return err
	}
	script, err := GenerateDVRPortSetupScript(cfg)
	if err != nil {
		return err
	}
	cmd := exec.Command("bash", "-c", script)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("DVR port setup failed (%v): %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

// DetectActiveSSHInterface inspects $SSH_CONNECTION (walking /proc ancestor environments
// when sudo / sudo-rs strips environment variables) and returns the Linux interface name
// and IP currently carrying the user's SSH session, if any.
func DetectActiveSSHInterface() (ifaceName, serverIP string) {
	if v := os.Getenv("SSH_CONNECTION"); v != "" {
		return detectSSHInterfaceFromEnv(v)
	}
	if v := findSSHConnectionInAncestors(os.Getppid(), 8); v != "" {
		return detectSSHInterfaceFromEnv(v)
	}
	return "", ""
}

func findSSHConnectionInAncestors(startPID, maxDepth int) string {
	pid := startPID
	for depth := 0; depth < maxDepth && pid > 1; depth++ {
		if envBytes, err := os.ReadFile(fmt.Sprintf("/proc/%d/environ", pid)); err == nil {
			if val := extractEnvVar(envBytes, "SSH_CONNECTION"); val != "" {
				return val
			}
		}
		statBytes, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
		if err != nil {
			break
		}
		ppid := parsePPIDFromProcStat(string(statBytes))
		if ppid <= 1 || ppid == pid {
			break
		}
		pid = ppid
	}
	return ""
}

func extractEnvVar(procEnviron []byte, key string) string {
	prefix := key + "="
	for _, entry := range strings.Split(string(procEnviron), "\x00") {
		if strings.HasPrefix(entry, prefix) {
			return strings.TrimSpace(entry[len(prefix):])
		}
	}
	return ""
}

func parsePPIDFromProcStat(stat string) int {
	// /proc/<pid>/stat format: "<pid> (<comm>) <state> <ppid> ..."
	// comm may contain spaces or parentheses, so anchor on the final ')'.
	idx := strings.LastIndexByte(stat, ')')
	if idx < 0 || idx+1 >= len(stat) {
		return 0
	}
	fields := strings.Fields(stat[idx+1:])
	if len(fields) < 2 {
		return 0
	}
	ppid, err := strconv.Atoi(fields[1])
	if err != nil {
		return 0
	}
	return ppid
}

func detectSSHInterfaceFromEnv(sshConn string) (ifaceName, serverIP string) {
	fields := strings.Fields(strings.TrimSpace(sshConn))
	if len(fields) < 3 {
		return "", ""
	}
	targetIP := net.ParseIP(fields[2])
	if targetIP == nil {
		return "", ""
	}
	ifaces, err := net.Interfaces()
	if err != nil {
		return "", targetIP.String()
	}
	for _, iface := range ifaces {
		addrs, err := iface.Addrs()
		if err != nil {
			continue
		}
		for _, a := range addrs {
			if ipNet, ok := a.(*net.IPNet); ok && ipNet.IP.Equal(targetIP) {
				return iface.Name, targetIP.String()
			}
		}
	}
	return "", targetIP.String()
}

// ValidateSafeDVRPort ensures CameraSplit never flushes or hijacks the interface carrying the live SSH session.
func ValidateSafeDVRPort(cfg *config.Config) error {
	if !cfg.Network.DVRPort.Enabled {
		return nil
	}
	sshIface, sshIP := DetectActiveSSHInterface()
	if sshIface != "" && cfg.Network.DVRPort.EffectiveInterface() == sshIface {
		return fmt.Errorf("refusing to configure %s as the DVR proxy port because your active SSH session (%s) is connected on it; choose a different spare NIC", sshIface, sshIP)
	}
	return nil
}

// ApplyTeardown removes all CameraSplit MacVLAN interfaces and policy routing rules.
func ApplyTeardown(cfg *config.Config) error {
	script := GenerateTeardownScript(cfg)
	cmd := exec.Command("bash", "-c", script)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("network teardown failed (%v): %s", err, strings.TrimSpace(string(out)))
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
		if isVirtualInterface(iface.Name) {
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
func GenerateSystemdUnit(binaryPath, configPath string, withNetSetup bool) string {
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
	if withNetSetup {
		b.WriteString(fmt.Sprintf("ExecStartPre=%s net setup --config %s\n", binaryPath, configPath))
	}
	b.WriteString(fmt.Sprintf("ExecStart=%s serve --config %s\n", binaryPath, configPath))
	b.WriteString("ExecReload=/bin/kill -HUP $MAINPID\n")
	if withNetSetup {
		b.WriteString(fmt.Sprintf("ExecStopPost=-%s net teardown --config %s\n", binaryPath, configPath))
	}
	b.WriteString("Restart=always\n")
	b.WriteString("RestartSec=5\n")
	b.WriteString("LimitNOFILE=65536\n")
	b.WriteString("# Allow binding privileged ports (<1024), SO_BINDTODEVICE DHCP, VLANs, and MacVLAN\n")
	b.WriteString("AmbientCapabilities=CAP_NET_BIND_SERVICE CAP_NET_ADMIN CAP_NET_RAW\n")
	b.WriteString("CapabilityBoundingSet=CAP_NET_BIND_SERVICE CAP_NET_ADMIN CAP_NET_RAW\n\n")

	b.WriteString("[Install]\n")
	b.WriteString("WantedBy=multi-user.target\n")
	return b.String()
}

// ListHostInterfaces returns all non-loopback, non-virtual host Ethernet interfaces —
// including unassigned spare NICs (with no IP yet) on a multi-NIC server, plus live link-carrier state.
func ListHostInterfaces() []map[string]string {
	ifaces, err := net.Interfaces()
	if err != nil {
		return nil
	}
	var result []map[string]string
	for _, iface := range ifaces {
		if iface.Flags&net.FlagLoopback != 0 || isVirtualInterface(iface.Name) {
			continue
		}

		ipStr, cidrStr, subnetStr := "", "", ""
		addrs, _ := iface.Addrs()
		for _, a := range addrs {
			if ipNet, ok := a.(*net.IPNet); ok {
				if v4 := ipNet.IP.To4(); v4 != nil {
					ones, _ := ipNet.Mask.Size()
					ipStr = v4.String()
					cidrStr = v4.String() + "/" + strconv.Itoa(ones)
					subnetStr = (&net.IPNet{IP: v4.Mask(ipNet.Mask), Mask: ipNet.Mask}).String()
					break
				}
			}
		}

		state := "down"
		if iface.Flags&net.FlagUp != 0 {
			state = "up"
		}
		carrier := readCarrierState(iface.Name)

		result = append(result, map[string]string{
			"name":    iface.Name,
			"ip":      ipStr,
			"cidr":    cidrStr,
			"subnet":  subnetStr,
			"mac":     iface.HardwareAddr.String(),
			"state":   state,
			"carrier": carrier,
		})
	}
	return result
}

func isVirtualInterface(name string) bool {
	for _, p := range []string{"cs_cam", "veth", "br-", "docker", "virbr", "tailscale", "wg", "lo"} {
		if strings.HasPrefix(name, p) {
			return true
		}
	}
	return false
}

func readCarrierState(ifaceName string) string {
	data, err := os.ReadFile(filepath.Join("/sys/class/net", ifaceName, "carrier"))
	if err == nil {
		v := strings.TrimSpace(string(data))
		if v == "1" {
			return "up"
		}
		if v == "0" {
			return "down"
		}
	}
	op, err := os.ReadFile(filepath.Join("/sys/class/net", ifaceName, "operstate"))
	if err == nil {
		return strings.TrimSpace(string(op))
	}
	return "unknown"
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

// SuggestMacVLANStartIP picks a sensible starting IP for cameraCount virtual cameras inside subnetCIDR
// without overflowing the subnet broadcast address (e.g. .201 for <=50 cameras on a /24,
// or earlier in the subnet when more cameras are configured).
func SuggestMacVLANStartIP(subnetCIDR string, cameraCount int) string {
	if cameraCount <= 0 {
		cameraCount = 16
	}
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
	if hostBits < 2 {
		return base.String()
	}
	totalHosts := uint32(1)<<uint(hostBits) - 2 // usable hosts excluding network & broadcast
	baseVal := uint32(base[0])<<24 | uint32(base[1])<<16 | uint32(base[2])<<8 | uint32(base[3])

	var offset uint32 = 201
	if uint32(cameraCount) > totalHosts {
		offset = 2
	} else if offset+uint32(cameraCount)-1 > totalHosts {
		// Place cleanly near the top of the subnet, leaving room for all cameraCount cameras
		if totalHosts > uint32(cameraCount)+10 {
			offset = totalHosts - uint32(cameraCount) - 4
		} else {
			offset = 2
		}
	}

	val := baseVal + offset
	return net.IPv4(byte(val>>24), byte(val>>16), byte(val>>8), byte(val)).String()
}

// InstallSystemdService writes /etc/systemd/system/camerasplit.service, reloads systemd,
// enables the unit on boot, and restarts it. Requires root.
func InstallSystemdService(binaryPath, configPath string, withNetSetup bool) error {
	return installSystemd(binaryPath, configPath, withNetSetup, true)
}

// StageSystemdService writes and enables /etc/systemd/system/camerasplit.service without starting it yet,
// allowing the admin to finish UDM DHCP/VLAN updates before running `sudo systemctl start camerasplit`.
func StageSystemdService(binaryPath, configPath string, withNetSetup bool) error {
	return installSystemd(binaryPath, configPath, withNetSetup, false)
}

func installSystemd(binaryPath, configPath string, withNetSetup, startNow bool) error {
	unit := GenerateSystemdUnit(binaryPath, configPath, withNetSetup)
	if err := writeSystemdUnitFile("/etc/systemd/system/camerasplit.service", unit); err != nil {
		return err
	}
	steps := [][]string{
		{"daemon-reload"},
		{"enable", "camerasplit.service"},
	}
	if startNow {
		steps = append(steps, []string{"restart", "camerasplit.service"})
	}
	for _, args := range steps {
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
