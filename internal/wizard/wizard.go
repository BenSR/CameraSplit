package wizard

import (
	"bufio"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"time"

	"golang.org/x/term"

	"github.com/BenSR/CameraSplit/internal/config"
	"github.com/BenSR/CameraSplit/internal/dvrport"
	"github.com/BenSR/CameraSplit/internal/hikvision"
	"github.com/BenSR/CameraSplit/internal/network"
)

// ErrCancelled is returned when the user chooses to abort the setup wizard.
var ErrCancelled = errors.New("setup cancelled by user")

// Options configures I/O and system hooks for the interactive setup wizard (injectable for tests).
type Options struct {
	ConfigPath         string
	BinaryPath         string
	In                 io.Reader
	Out                io.Writer
	IsTTY              bool
	IsRoot             bool
	NoColor            bool
	ListIfaces         func() []map[string]string
	DefaultIface       func() string
	DefaultGW          func() string
	PrimaryIP          func() string
	ActiveSSHFn        func() (string, string)
	DiscoverFn         func(ctx context.Context, host string, httpPort, rtspPort int, user, pass string) (*hikvision.DiscoveryResult, error)
	SetupDVRPortFn     func(cfg *config.Config) error
	BootstrapDVRDHCPFn func(ctx context.Context, cfg *config.Config) (leased bool, clientMAC string, err error)
	StartDVRWebProxyFn func(cfg *config.Config) (stop func(), err error)
	ProbeDVRFn         func(ctx context.Context, host string, httpPort int) error
	SetupNetFn         func(cfg *config.Config) error
	InstallSvcFn       func(binaryPath, configPath string, withNetSetup bool) error
	StageSvcFn         func(binaryPath, configPath string, withNetSetup bool) error
}

// Wizard drives an interactive, menu-based configuration & installation flow.
type Wizard struct {
	opts             Options
	reader           *bufio.Reader
	color            bool
	sshIface         string
	sshIP            string
	dedicatedCamNIC  string
	dvrUnreachable   bool
	stopTempWebProxy func()
}

// New creates an interactive setup Wizard with sensible defaults for real terminal usage.
func New(opts Options) *Wizard {
	if opts.In == nil {
		opts.In = os.Stdin
	}
	if opts.Out == nil {
		opts.Out = os.Stdout
	}
	if f, ok := opts.In.(*os.File); ok && !opts.IsTTY {
		opts.IsTTY = term.IsTerminal(int(f.Fd()))
	}
	if opts.BinaryPath == "" {
		if exe, err := os.Executable(); err == nil && exe != "" {
			opts.BinaryPath = exe
		} else {
			opts.BinaryPath = "/usr/local/bin/camerasplit"
		}
	}
	if opts.ConfigPath == "" {
		if opts.IsRoot {
			opts.ConfigPath = "/etc/camerasplit/camerasplit.yaml"
		} else {
			opts.ConfigPath = "camerasplit.yaml"
		}
	}
	if opts.ListIfaces == nil {
		opts.ListIfaces = network.ListHostInterfaces
	}
	if opts.DefaultIface == nil {
		opts.DefaultIface = network.DetectDefaultInterface
	}
	if opts.DefaultGW == nil {
		opts.DefaultGW = network.DetectDefaultGateway
	}
	if opts.PrimaryIP == nil {
		opts.PrimaryIP = config.DetectPrimaryIP
	}
	if opts.ActiveSSHFn == nil {
		opts.ActiveSSHFn = network.DetectActiveSSHInterface
	}
	if opts.DiscoverFn == nil {
		opts.DiscoverFn = func(ctx context.Context, host string, httpPort, rtspPort int, user, pass string) (*hikvision.DiscoveryResult, error) {
			client := hikvision.NewClient(host, httpPort, rtspPort, user, pass, 10*time.Second)
			return client.Discover(ctx)
		}
	}
	if opts.SetupDVRPortFn == nil {
		opts.SetupDVRPortFn = network.ApplyDVRPortOnly
	}
	if opts.BootstrapDVRDHCPFn == nil {
		out := opts.Out
		opts.BootstrapDVRDHCPFn = func(ctx context.Context, cfg *config.Config) (bool, string, error) {
			return bootstrapDVRDHCP(ctx, cfg, out)
		}
	}
	if opts.StartDVRWebProxyFn == nil {
		opts.StartDVRWebProxyFn = startWizardDVRWebProxy
	}
	if opts.ProbeDVRFn == nil {
		opts.ProbeDVRFn = probeDVRTCP
	}
	if opts.SetupNetFn == nil {
		opts.SetupNetFn = network.ApplySetup
	}
	if opts.InstallSvcFn == nil {
		opts.InstallSvcFn = network.InstallSystemdService
	}
	if opts.StageSvcFn == nil {
		opts.StageSvcFn = network.StageSystemdService
	}

	useColor := !opts.NoColor && os.Getenv("NO_COLOR") == ""
	if f, ok := opts.Out.(*os.File); ok {
		useColor = useColor && term.IsTerminal(int(f.Fd()))
	} else {
		useColor = false
	}

	sshIface, sshIP := opts.ActiveSSHFn()

	return &Wizard{
		opts:     opts,
		reader:   bufio.NewReader(opts.In),
		color:    useColor,
		sshIface: sshIface,
		sshIP:    sshIP,
	}
}

func (w *Wizard) style(code, s string) string {
	if !w.color {
		return s
	}
	return "\033[" + code + "m" + s + "\033[0m"
}

func (w *Wizard) bold(s string) string   { return w.style("1", s) }
func (w *Wizard) cyan(s string) string   { return w.style("36", s) }
func (w *Wizard) green(s string) string  { return w.style("32", s) }
func (w *Wizard) yellow(s string) string { return w.style("33", s) }
func (w *Wizard) red(s string) string    { return w.style("31", s) }
func (w *Wizard) dim(s string) string    { return w.style("2", s) }

func (w *Wizard) banner() {
	fmt.Fprintln(w.opts.Out)
	fmt.Fprintln(w.opts.Out, w.cyan("=================================================================="))
	fmt.Fprintln(w.opts.Out, w.bold("  CameraSplit Interactive Setup — Hikvision DVR -> UniFi Protect"))
	fmt.Fprintln(w.opts.Out, w.cyan("=================================================================="))
	fmt.Fprintf(w.opts.Out, "  Config file : %s\n", w.opts.ConfigPath)
	if w.sshIface != "" {
		fmt.Fprintf(w.opts.Out, "  Active SSH  : %s (%s) — %s\n",
			w.cyan(w.sshIface), w.sshIP, w.green("PROTECTED (stays on UDM DHCP; never flushed)"))
	}
	fmt.Fprintf(w.opts.Out, "  Tip         : Press %s to accept any [default] option.\n", w.bold("Enter"))
	fmt.Fprintln(w.opts.Out)
}

func (w *Wizard) section(step int, title string) {
	fmt.Fprintln(w.opts.Out)
	fmt.Fprintf(w.opts.Out, "%s %s\n", w.cyan(fmt.Sprintf("[Step %d/7]", step)), w.bold(title))
	fmt.Fprintln(w.opts.Out, w.dim("------------------------------------------------------------------"))
}

// Run executes the complete 7-step SSH-safe guided setup wizard and returns the resulting saved Config.
func (w *Wizard) Run(ctx context.Context) (*config.Config, error) {
	defer w.closeTempWebProxy()
	w.banner()

	var cfg *config.Config
	discoverOnly := false

	// Step 1: Check for existing configuration / DVR model
	if existing, err := config.Load(w.opts.ConfigPath); err == nil {
		w.section(1, "Existing Configuration Detected")
		fmt.Fprintf(w.opts.Out, "Found existing config for %s (%s, %d channels, mode=%s).\n\n",
			existing.DVR.Model, existing.DVR.Host, len(existing.Channels), existing.Network.Mode)
		choice, err := w.selectMenu("What would you like to do?", []string{
			"Edit existing configuration (keeps adopted MACs & UUIDs safe)",
			"Re-run Hikvision DVR auto-discovery only & save",
			"Start fresh with a new configuration",
			"Cancel",
		}, 1)
		if err != nil {
			return nil, err
		}
		switch choice {
		case 1:
			cfg = existing
		case 2:
			cfg = existing
			discoverOnly = true
		case 3:
			cfg = nil
		case 4:
			return nil, ErrCancelled
		}
	} else {
		w.section(1, "Select Your Hikvision DVR Model")
	}

	if cfg == nil {
		modelChoice, err := w.selectMenu("Which Hikvision DVR / NVR are you splitting? (Auto-discovery in Step 3 adjusts to exact channels found)", []string{
			"Hikvision DS-7216HUHI-K2 (starts with 16 channels; supports up to 32 hybrid)",
			"Hikvision DS-7208HUHI-K2 (8-Channel)",
			"Hikvision DS-7204HUHI-K2 (4-Channel)",
			"Other Hikvision DVR / NVR (choose custom channel count 1-256)",
		}, 1)
		if err != nil {
			return nil, err
		}
		model := config.DefaultModel
		chCount := 16
		switch modelChoice {
		case 2:
			model = "DS-7208HUHI-K2"
			chCount = 8
		case 3:
			model = "DS-7204HUHI-K2"
			chCount = 4
		case 4:
			model, err = w.promptString("DVR / NVR model name", "DS-7216HUHI-K2", false)
			if err != nil {
				return nil, err
			}
			chCount, err = w.promptInt(fmt.Sprintf("Number of camera channels (1-%d)", config.MaxChannels), 16, 1, config.MaxChannels)
			if err != nil {
				return nil, err
			}
		}
		cfg = config.DefaultDS7216Config("192.168.1.64", "admin", "", chCount)
		cfg.DVR.Model = model
	}

	// Step 2: Appliance Network Wiring (Dual-NIC Management+Camera, Single-NIC, or Isolated DVR Proxy Port)
	if !discoverOnly {
		w.section(2, "Appliance Network Wiring (Management DHCP vs Camera Traffic)")
		if err := w.configurePreSetupDVRPort(ctx, cfg); err != nil {
			return nil, err
		}
	} else if cfg.Network.DVRPort.Enabled && cfg.Network.DVRPort.WebProxyListen != "" {
		w.ensureTempWebProxy(cfg)
	}

	// Step 3: DVR Connection & Live ISAPI Discovery
	w.section(3, "Hikvision DVR Connection & Auto-Discovery")
	if err := w.configureDVR(ctx, cfg); err != nil {
		return nil, err
	}

	if !discoverOnly {
		// Step 4: Channels & Motion Bridge
		w.section(4, "Channel Selection & Motion Events")
		if err := w.configureChannels(cfg); err != nil {
			return nil, err
		}

		// Step 5: Camera Traffic Network (UDM / UniFi Protect)
		w.section(5, "Camera Traffic Network (UDM / UniFi Protect)")
		if err := w.configureUplinkNetworking(cfg); err != nil {
			return nil, err
		}

		// Step 6: ONVIF Auth, RTSP Mode & Web Dashboard
		w.section(6, "ONVIF Security, RTSP Proxy & Web Dashboard")
		if err := w.configureServices(cfg); err != nil {
			return nil, err
		}
	}

	cfg.ApplyDefaults()
	if err := cfg.Validate(); err != nil {
		return nil, fmt.Errorf("configuration validation failed: %w", err)
	}

	// Step 7: Review, UDM Cutover Checklist, Save & Safe Apply
	w.section(7, "Review, UDM Cutover & Apply")
	w.printSummary(cfg)

	saveOK, err := w.promptYesNo(fmt.Sprintf("Save configuration to %s?", w.opts.ConfigPath), true)
	if err != nil {
		return nil, err
	}
	if !saveOK {
		return nil, ErrCancelled
	}
	if err := config.Save(w.opts.ConfigPath, cfg); err != nil {
		return nil, err
	}
	fmt.Fprintf(w.opts.Out, "%s Saved configuration to %s (permissions 0600)\n", w.green("✓"), w.opts.ConfigPath)

	w.offerSystemApply(cfg)
	return cfg, nil
}

func (w *Wizard) configureDVR(ctx context.Context, cfg *config.Config) error {
	// If Step 2 already determined the DVR isn't reachable yet (e.g., isolated DVR port not
	// brought up or DHCP lease hasn't arrived yet), skip prompting for credentials and live
	// discovery so the user isn't asked for a login that cannot be tested yet.
	if w.dvrUnreachable {
		fmt.Fprintf(w.opts.Out, "%s DVR at %s:%d is not reachable yet — skipping DVR login & live auto-discovery for now.\n",
			w.yellow("!"), cfg.DVR.Host, cfg.DVR.HTTPPort)
		fmt.Fprintln(w.opts.Out, "  Once camerasplit is running and the DVR is online, enter credentials & auto-discover via:")
		fmt.Fprintln(w.opts.Out, "    sudo camerasplit setup   (or the Web Dashboard on :8090)")
		return nil
	}

	for {
		host, err := w.promptString("Hikvision DVR IP address or hostname", cfg.DVR.Host, false)
		if err != nil {
			return err
		}
		cfg.DVR.Host = host

		httpPort, err := w.promptInt("DVR HTTP / ISAPI port", cfg.DVR.HTTPPort, 1, 65535)
		if err != nil {
			return err
		}
		cfg.DVR.HTTPPort = httpPort

		rtspPort, err := w.promptInt("DVR RTSP port", cfg.DVR.RTSPPort, 1, 65535)
		if err != nil {
			return err
		}
		cfg.DVR.RTSPPort = rtspPort

		// Verify the DVR is reachable before asking for credentials and live discovery.
		if probeErr := w.opts.ProbeDVRFn(ctx, cfg.DVR.Host, cfg.DVR.HTTPPort); probeErr != nil {
			fmt.Fprintf(w.opts.Out, "%s Cannot reach DVR at %s:%d right now (%v).\n\n",
				w.yellow("!"), cfg.DVR.Host, cfg.DVR.HTTPPort, probeErr)
			choice, err := w.selectMenu("How would you like to proceed?", []string{
				"Skip DVR login for now & continue with default channels (set credentials once DVR is online)",
				"Re-enter DVR IP / port and retry",
				"Enter DVR username & password anyway and continue offline",
			}, 1)
			if err != nil {
				return err
			}
			switch choice {
			case 1:
				w.dvrUnreachable = true
				return nil
			case 2:
				continue
			case 3:
				user, err := w.promptString("DVR username", cfg.DVR.Username, false)
				if err != nil {
					return err
				}
				cfg.DVR.Username = user
				pass, err := w.promptPassword("DVR password", cfg.DVR.Password != "")
				if err != nil {
					return err
				}
				if pass != "" {
					cfg.DVR.Password = pass
				}
				return nil
			}
		}

		user, err := w.promptString("DVR username", cfg.DVR.Username, false)
		if err != nil {
			return err
		}
		cfg.DVR.Username = user

		pass, err := w.promptPassword("DVR password", cfg.DVR.Password != "")
		if err != nil {
			return err
		}
		if pass != "" {
			cfg.DVR.Password = pass
		}

		doDiscover, err := w.promptYesNo("Connect to DVR now to auto-discover channels, names & check H.264/H.265?", true)
		if err != nil {
			return err
		}
		if !doDiscover {
			return nil
		}

		fmt.Fprintf(w.opts.Out, "Querying Hikvision ISAPI at http://%s:%d ...\n", cfg.DVR.Host, cfg.DVR.HTTPPort)
		discCtx, cancel := context.WithTimeout(ctx, 12*time.Second)
		res, discErr := w.opts.DiscoverFn(discCtx, cfg.DVR.Host, cfg.DVR.HTTPPort, cfg.DVR.RTSPPort, cfg.DVR.Username, cfg.DVR.Password)
		cancel()

		if discErr != nil {
			fmt.Fprintf(w.opts.Out, "%s Auto-discovery failed: %v\n\n", w.yellow("!"), discErr)
			next, err := w.selectMenu("How would you like to proceed?", []string{
				"Re-enter DVR IP / credentials and retry",
				"Continue offline using standard DS-7216HUHI-K2 channel defaults",
				"Cancel setup",
			}, 1)
			if err != nil {
				return err
			}
			switch next {
			case 1:
				continue
			case 2:
				return nil
			default:
				return ErrCancelled
			}
		}

		fmt.Fprintf(w.opts.Out, "%s Connected to %s (FW %s) — discovered %d channels:\n\n",
			w.green("✓"), res.Device.Model, res.Device.FirmwareVersion, len(res.Channels))

		h265Count := 0
		for _, ch := range res.Channels {
			sig := w.green("SIGNAL")
			if !ch.SignalPresent {
				sig = w.dim("NO VID")
			}
			codecTag := w.green(ch.MainStream.Codec)
			if len(ch.Warnings) > 0 {
				h265Count++
				codecTag = w.yellow(ch.MainStream.Codec + " (WARN: switch to H.264 on DVR)")
			}
			fmt.Fprintf(w.opts.Out, "  CH %02d  %-18s  [%s]  %dx%d@%dfps  %s\n",
				ch.ID, truncate(ch.Name, 18), sig, ch.MainStream.Width, ch.MainStream.Height, ch.MainStream.FPS, codecTag)
		}
		if h265Count > 0 {
			fmt.Fprintf(w.opts.Out, "\n%s %d channel(s) reported H.265/SmartCodec. UniFi Protect ONVIF requires H.264.\n",
				w.yellow("Note:"), h265Count)
			fmt.Fprintln(w.opts.Out, "  On your DS-7216HUHI-K2 web UI: Configuration -> Video/Audio -> Video -> Video Encoding: H.264.")
		}
		fmt.Fprintln(w.opts.Out)

		hikvision.ApplyDiscovery(cfg, res)
		return nil
	}
}

func (w *Wizard) configureChannels(cfg *config.Config) error {
	activeCount := 0
	for _, ch := range cfg.Channels {
		if ch.Enabled {
			activeCount++
		}
	}

	opts := []string{
		fmt.Sprintf("Keep current selection (%d of %d channels enabled)  [Recommended]", activeCount, len(cfg.Channels)),
		fmt.Sprintf("Enable ALL %d channels", len(cfg.Channels)),
		"Pick / toggle / rename individual channels interactively",
	}
	choice, err := w.selectMenu("Which channels should CameraSplit expose to UniFi Protect?", opts, 1)
	if err != nil {
		return err
	}

	switch choice {
	case 2:
		for i := range cfg.Channels {
			cfg.Channels[i].Enabled = true
		}
	case 3:
		if err := w.interactiveChannelEditor(cfg); err != nil {
			return err
		}
	}

	motion, err := w.promptYesNo("Bridge Hikvision DVR motion detection (VMD) alerts to UniFi Protect?", cfg.DVR.MotionEvents)
	if err != nil {
		return err
	}
	cfg.DVR.MotionEvents = motion
	return nil
}

func (w *Wizard) interactiveChannelEditor(cfg *config.Config) error {
	for {
		fmt.Fprintln(w.opts.Out)
		for _, ch := range cfg.Channels {
			mark := w.dim("[ ]")
			if ch.Enabled {
				mark = w.green("[x]")
			}
			fmt.Fprintf(w.opts.Out, "  %s CH %02d  %-20s (%dx%d %s)\n",
				mark, ch.ID, ch.Name, ch.MainStream.Width, ch.MainStream.Height, ch.MainStream.Codec)
		}
		fmt.Fprintln(w.opts.Out, w.dim("\nCommands: toggle numbers (e.g. '1,3,5' or '9-16'), 'all', 'none', 'add [N]', 'remove <ids>', 'rename <ch> <Name>', or 'done'"))
		cmd, err := w.promptString("Channel editor", "done", true)
		if err != nil {
			return err
		}
		cmd = strings.TrimSpace(cmd)
		low := strings.ToLower(cmd)
		switch {
		case low == "" || low == "done" || low == "d" || low == "q":
			enabled := 0
			for _, ch := range cfg.Channels {
				if ch.Enabled {
					enabled++
				}
			}
			if enabled == 0 {
				fmt.Fprintln(w.opts.Out, w.yellow("At least one channel should be enabled."))
				continue
			}
			return nil
		case low == "all":
			for i := range cfg.Channels {
				cfg.Channels[i].Enabled = true
			}
		case low == "none":
			for i := range cfg.Channels {
				cfg.Channels[i].Enabled = false
			}
		case low == "add" || strings.HasPrefix(low, "add "):
			count := 1
			if strings.HasPrefix(low, "add ") {
				if n, err := strconv.Atoi(strings.TrimSpace(cmd[4:])); err == nil && n > 0 {
					count = n
				}
			}
			maxID := 0
			for _, ch := range cfg.Channels {
				if ch.ID > maxID {
					maxID = ch.ID
				}
			}
			added := 0
			for k := 0; k < count && maxID+1 <= config.MaxChannels; k++ {
				maxID++
				cfg.Channels = append(cfg.Channels, config.DefaultHikvisionChannel(maxID, cfg.Network.Mode))
				added++
			}
			fmt.Fprintf(w.opts.Out, "%s Added %d channel(s) (total: %d).\n", w.green("✓"), added, len(cfg.Channels))
		case strings.HasPrefix(low, "remove ") || strings.HasPrefix(low, "rm "):
			arg := strings.TrimSpace(cmd[strings.IndexByte(cmd, ' ')+1:])
			ids := parseChannelList(arg)
			if len(ids) == 0 {
				fmt.Fprintln(w.opts.Out, w.yellow("Usage: remove <channel numbers, e.g. 9-16>"))
				continue
			}
			drop := make(map[int]bool, len(ids))
			for _, id := range ids {
				drop[id] = true
			}
			var kept []config.ChannelConfig
			for _, ch := range cfg.Channels {
				if !drop[ch.ID] {
					kept = append(kept, ch)
				}
			}
			if len(kept) == 0 {
				fmt.Fprintln(w.opts.Out, w.yellow("Cannot remove all channels; at least one channel is required."))
				continue
			}
			cfg.Channels = kept
			fmt.Fprintf(w.opts.Out, "%s Removed selected channel(s) (remaining: %d).\n", w.green("✓"), len(cfg.Channels))
		case strings.HasPrefix(low, "rename "):
			parts := strings.SplitN(strings.TrimSpace(cmd[7:]), " ", 2)
			if len(parts) != 2 {
				fmt.Fprintln(w.opts.Out, w.yellow("Usage: rename <channel_number> <New Name>"))
				continue
			}
			id, err := strconv.Atoi(parts[0])
			if err != nil {
				fmt.Fprintln(w.opts.Out, w.yellow("Invalid channel number."))
				continue
			}
			found := false
			for i := range cfg.Channels {
				if cfg.Channels[i].ID == id {
					cfg.Channels[i].Name = strings.TrimSpace(parts[1])
					found = true
					break
				}
			}
			if !found {
				fmt.Fprintf(w.opts.Out, "%s Channel %d not found.\n", w.yellow("!"), id)
			}
		default:
			ids := parseChannelList(cmd)
			if len(ids) == 0 {
				fmt.Fprintln(w.opts.Out, w.yellow("Unrecognized command. Enter channel numbers (e.g. 1-4), 'add 4', 'remove 9-16', 'rename 1 Gate', or 'done'."))
				continue
			}
			for _, id := range ids {
				for i := range cfg.Channels {
					if cfg.Channels[i].ID == id {
						cfg.Channels[i].Enabled = !cfg.Channels[i].Enabled
					}
				}
			}
		}
	}
}

func (w *Wizard) configurePreSetupDVRPort(ctx context.Context, cfg *config.Config) error {
	w.dvrUnreachable = false
	ifaces := w.opts.ListIfaces()
	mgmtNIC := w.sshIface
	if mgmtNIC == "" {
		mgmtNIC = w.opts.DefaultIface()
	}

	if w.sshIface != "" {
		fmt.Fprintf(w.opts.Out, "  %s Your Management NIC (%s) stays on normal UDM DHCP and will never be flushed.\n\n",
			w.green("SSH-Safe:"), w.cyan(w.sshIface))
	}

	// Pick the smartest default based on existing config and detected NIC count.
	defWiring := 2 // Single-NIC default if box only has 1 NIC
	if cfg.Network.DVRPort.Enabled {
		defWiring = 3
	} else if len(ifaces) >= 2 {
		defWiring = 1 // Dual-NIC appliance: Management DHCP + Dedicated Camera Traffic NIC
	}

	wiringChoice, err := w.selectMenu("How is this Linux appliance wired to your switch / UDM?", []string{
		"Dual-NIC Appliance — Port 1 = Management (normal DHCP), Port 2 = Dedicated Camera Traffic NIC to switch/UDM  [Recommended]",
		"Single-NIC Appliance — One Ethernet cable to switch/UDM (shared Management DHCP + Camera traffic)",
		"Isolated DVR Proxy Port — Dedicated NIC plugged straight into Hikvision DVR (direct cable / own VLAN)",
	}, defWiring)
	if err != nil {
		return err
	}

	switch wiringChoice {
	case 1:
		cfg.Network.DVRPort = config.DVRPortConfig{Enabled: false}
		excludeMgmt := mgmtNIC
		defCamNIC := cfg.Network.Interface
		if defCamNIC == "" || defCamNIC == excludeMgmt {
			defCamNIC = ""
			for _, iface := range ifaces {
				if iface["name"] != excludeMgmt && iface["carrier"] == "up" {
					defCamNIC = iface["name"]
					break
				}
			}
			if defCamNIC == "" {
				for _, iface := range ifaces {
					if iface["name"] != excludeMgmt {
						defCamNIC = iface["name"]
						break
					}
				}
			}
		}
		camNIC, _, _, err := w.selectHostInterface(
			"Select the dedicated CAMERA TRAFFIC NIC (plugged into your switch/UDM for UniFi Protect; Management NIC excluded):",
			ifaces, defCamNIC, excludeMgmt,
		)
		if err != nil {
			return err
		}
		cfg.Network.Interface = camNIC
		w.dedicatedCamNIC = camNIC
		if mgmtNIC != "" {
			fmt.Fprintf(w.opts.Out, "  %s Management stays on %s (normal DHCP). Camera traffic will use %s.\n",
				w.green("✓"), w.cyan(mgmtNIC), w.cyan(camNIC))
		} else {
			fmt.Fprintf(w.opts.Out, "  %s Camera traffic will use dedicated NIC %s.\n", w.green("✓"), w.cyan(camNIC))
		}
		return nil

	case 2:
		cfg.Network.DVRPort = config.DVRPortConfig{Enabled: false}
		w.dedicatedCamNIC = ""
		return nil

	default:
		w.dedicatedCamNIC = ""
		if err := w.configureDVRProxyPort(cfg, ifaces, mgmtNIC); err != nil {
			return err
		}

		// Offer to bring up ONLY the DVR proxy NIC right now (never touching SSH uplink or MacVLANs)
		// and, if built-in DHCP is selected, hand the Hikvision its IP immediately so Step 3 works live!
		if !w.opts.IsRoot {
			w.dvrUnreachable = true
			return nil
		}

		bringUp, err := w.promptYesNo(
			fmt.Sprintf("Bring up the DVR proxy port (%s) right now so Step 3 can auto-discover your Hikvision? (SSH uplink untouched)",
				cfg.Network.DVRPort.EffectiveInterface()),
			true,
		)
		if err != nil {
			return err
		}
		if !bringUp {
			w.dvrUnreachable = true
			return nil
		}
		if err := w.opts.SetupDVRPortFn(cfg); err != nil {
			fmt.Fprintf(w.opts.Out, "%s Could not bring up DVR port yet: %v\n", w.yellow("!"), err)
			w.dvrUnreachable = true
			return nil
		}
		fmt.Fprintf(w.opts.Out, "%s DVR proxy port %s is UP (%s). Your SSH session was untouched.\n",
			w.green("✓"), cfg.Network.DVRPort.EffectiveInterface(), cfg.Network.DVRPort.LocalCIDR)

		if cfg.Network.DVRPort.DHCP {
			fmt.Fprintf(w.opts.Out, "  Waiting up to 5m for Hikvision DVR on %s to lease %s via isolated DHCP...\n",
				cfg.Network.DVRPort.EffectiveInterface(), w.cyan(cfg.DVR.Host))
			fmt.Fprintf(w.opts.Out, "  %s Unplug & replug the DVR Ethernet cable (or reboot the DVR) to trigger an immediate lease, or press %s to skip.\n",
				w.dim("Tip:"), w.bold("Ctrl+C"))
			leased, clientMAC, derr := w.opts.BootstrapDVRDHCPFn(ctx, cfg)
			if derr != nil {
				fmt.Fprintf(w.opts.Out, "  %s Temporary DHCP bootstrap failed: %v\n", w.yellow("!"), derr)
				w.dvrUnreachable = true
			} else if leased {
				fmt.Fprintf(w.opts.Out, "  %s Hikvision DVR leased %s (MAC %s) — ready for live discovery!\n",
					w.green("✓"), w.cyan(cfg.DVR.Host), clientMAC)
			} else {
				fmt.Fprintf(w.opts.Out, "  %s Skipped waiting for DVR DHCP lease — will skip DVR login until camerasplit starts.\n",
					w.yellow("!"))
				w.dvrUnreachable = true
			}
		}

		if !w.dvrUnreachable && cfg.Network.DVRPort.WebProxyListen != "" {
			w.ensureTempWebProxy(cfg)
		}
		return nil
	}
}

func (w *Wizard) configureUplinkNetworking(cfg *config.Config) error {
	ifaces := w.opts.ListIfaces()
	defIface := cfg.Network.Interface
	if defIface == "" {
		defIface = w.sshIface
	}
	if defIface == "" {
		defIface = w.opts.DefaultIface()
	}

	if w.dedicatedCamNIC != "" {
		fmt.Fprintf(w.opts.Out, "  %s Virtual cameras will bind to dedicated Camera Traffic NIC %s — your Management NIC stays untouched on normal DHCP.\n\n",
			w.green("Dual-NIC:"), w.cyan(w.dedicatedCamNIC))
	} else if w.sshIface != "" {
		fmt.Fprintf(w.opts.Out, "  %s Virtual cameras attach as child interfaces on your uplink NIC — %s keeps its UDM DHCP IP for SSH & Dashboard.\n\n",
			w.green("Note:"), w.cyan(w.sshIface))
	}

	defaultMode := 1
	switch cfg.Network.Mode {
	case config.NetworkModeMultiPort:
		defaultMode = 2
	case config.NetworkModeStaticIPs:
		defaultMode = 3
	}

	modeChoice, err := w.selectMenu("Choose how virtual cameras appear on your UDM / UniFi Protect network:", []string{
		"Native Linux MacVLAN — Dedicated LAN IP + real MAC per camera  [Recommended for UniFi Auto-Discovery]",
		"Multi-Port Mode — Single host IP, sequential ports per camera (zero host NIC changes; manual Advanced Adoption)",
		"Static Pre-Configured IPs — You manage host interfaces/IPs yourself",
	}, defaultMode)
	if err != nil {
		return err
	}

	switch modeChoice {
	case 1:
		cfg.Network.Mode = config.NetworkModeMacVLAN
		var selectedIface, selectedSubnet, hostIP string
		if w.dedicatedCamNIC != "" {
			selectedIface = w.dedicatedCamNIC
			for _, iface := range ifaces {
				if iface["name"] == selectedIface {
					selectedSubnet = iface["subnet"]
					hostIP = iface["ip"]
					break
				}
			}
			fmt.Fprintf(w.opts.Out, "  Using dedicated Camera Traffic NIC: %s\n", w.cyan(selectedIface))
		} else {
			selectedIface, selectedSubnet, hostIP, err = w.selectHostInterface(
				"Select your x86 box's UPLINK Ethernet NIC (connected to your UDM / UniFi Protect):",
				ifaces, defIface, cfg.Network.DVRPort.Interface,
			)
			if err != nil {
				return err
			}
		}
		cfg.Network.Interface = selectedIface

		uplinkVLAN, err := w.promptInt(
			fmt.Sprintf("802.1Q VLAN ID on %s (0 = switch port already untagged on Camera VLAN, or 1-4094 if trunk)", selectedIface),
			cfg.Network.VLANID, 0, 4094,
		)
		if err != nil {
			return err
		}
		cfg.Network.VLANID = uplinkVLAN

		defSubnet := cfg.Network.MacVLAN.Subnet
		if defSubnet == "" {
			defSubnet = selectedSubnet
		}
		if defSubnet == "" {
			defSubnet = "192.168.1.0/24"
		}
		subnet, err := w.promptCIDR("Camera Network / VLAN Subnet (CIDR)", defSubnet)
		if err != nil {
			return err
		}
		cfg.Network.MacVLAN.Subnet = subnet

		defGW := cfg.Network.MacVLAN.Gateway
		if defGW == "" || !isIPInCIDR(defGW, subnet) {
			if hostGW := w.opts.DefaultGW(); hostGW != "" && isIPInCIDR(hostGW, subnet) {
				defGW = hostGW
			} else {
				defGW = guessGatewayFromSubnet(subnet)
			}
		}
		gw, err := w.promptIPv4("Camera Network Gateway IP (UDM)", defGW)
		if err != nil {
			return err
		}
		cfg.Network.MacVLAN.Gateway = gw

		defStart := cfg.Network.MacVLAN.IPStart
		if defStart == "" || !isIPInCIDR(defStart, subnet) {
			defStart = network.SuggestMacVLANStartIP(subnet, len(cfg.Channels))
		}
		for {
			ipStart, err := w.promptIPv4(fmt.Sprintf("First camera IP (Channel 1; picks %d sequential IPs outside UDM DHCP)", len(cfg.Channels)), defStart)
			if err != nil {
				return err
			}
			endIP := offsetIPv4(ipStart, len(cfg.Channels)-1)
			fmt.Fprintf(w.opts.Out, "  Virtual camera IP range: %s -> %s\n", w.cyan(ipStart), w.cyan(endIP))

			dvrCheckIP := cfg.DVR.Host
			if cfg.Network.DVRPort.Enabled {
				dvrCheckIP = ""
			}
			if conflict := checkIPRangeConflict(ipStart, len(cfg.Channels), hostIP, dvrCheckIP, gw); conflict != "" {
				fmt.Fprintf(w.opts.Out, "%s Warning: %s\n", w.yellow("!"), conflict)
				ok, err := w.promptYesNo("Use this range anyway?", false)
				if err != nil {
					return err
				}
				if !ok {
					defStart = ipStart
					continue
				}
			}
			cfg.Network.MacVLAN.IPStart = ipStart
			break
		}

		portChoice, err := w.selectMenu("Ports to use on each virtual camera's dedicated IP:", []string{
			"Standard Unprivileged (ONVIF :8000, RTSP :8554)  [Recommended]",
			"Standard Camera Ports (ONVIF :80, RTSP :554)",
		}, 1)
		if err != nil {
			return err
		}
		onvifPort, rtspPort := 8000, 8554
		if portChoice == 2 {
			onvifPort, rtspPort = 80, 554
		}
		for i := range cfg.Channels {
			cfg.Channels[i].BindIP = "" // re-assigned sequentially from ip_start in ApplyDefaults
			cfg.Channels[i].ONVIFPort = onvifPort
			cfg.Channels[i].RTSPPort = rtspPort
		}

	case 2:
		cfg.Network.Mode = config.NetworkModeMultiPort
		cfg.Network.VLANID = 0
		defAdv := cfg.Network.AdvertiseIP
		if defAdv == "" {
			defAdv = w.opts.PrimaryIP()
		}
		advIP, err := w.promptIPv4("Host IP address to advertise to UniFi Protect", defAdv)
		if err != nil {
			return err
		}
		cfg.Network.AdvertiseIP = advIP

		baseONVIF, err := w.promptInt("Starting ONVIF port (Channel 1; increments per channel)", 8001, 1024, 65000)
		if err != nil {
			return err
		}
		baseRTSP, err := w.promptInt("Starting RTSP proxy port (Channel 1; increments per channel)", 8555, 1024, 65000)
		if err != nil {
			return err
		}
		for i := range cfg.Channels {
			cfg.Channels[i].BindIP = ""
			cfg.Channels[i].ONVIFPort = baseONVIF + i
			cfg.Channels[i].RTSPPort = baseRTSP + i
		}

	case 3:
		cfg.Network.Mode = config.NetworkModeStaticIPs
		defStart := network.SuggestMacVLANStartIP("192.168.1.0/24", len(cfg.Channels))
		ipStart, err := w.promptIPv4("First static IP (Channel 1; increments per channel)", defStart)
		if err != nil {
			return err
		}
		for i := range cfg.Channels {
			cfg.Channels[i].BindIP = offsetIPv4(ipStart, i)
			cfg.Channels[i].ONVIFPort = 8000
			cfg.Channels[i].RTSPPort = 8554
		}
	}

	wsd, err := w.promptYesNo("Enable ONVIF WS-Discovery multicast auto-discovery (UDP 3702)?", true)
	if err != nil {
		return err
	}
	cfg.Network.WSDiscovery = wsd
	return nil
}

func (w *Wizard) configureDVRProxyPort(cfg *config.Config, ifaces []map[string]string, uplinkDef string) error {
	dp := &cfg.Network.DVRPort
	dp.Enabled = true

	// Never let the user accidentally select the active SSH interface as the DVR proxy NIC.
	excludeNIC := w.sshIface

	// Suggest a non-uplink NIC (preferring one with LINK UP cable detected!)
	defDVRNIC := dp.Interface
	if defDVRNIC == "" || defDVRNIC == excludeNIC {
		defDVRNIC = ""
		for _, iface := range ifaces {
			if iface["name"] != uplinkDef && iface["name"] != excludeNIC && iface["carrier"] == "up" {
				defDVRNIC = iface["name"]
				break
			}
		}
		if defDVRNIC == "" {
			for _, iface := range ifaces {
				if iface["name"] != uplinkDef && iface["name"] != excludeNIC {
					defDVRNIC = iface["name"]
					break
				}
			}
		}
	}

	for {
		dvrNIC, _, _, err := w.selectHostInterface(
			"Select the physical NIC plugged into your Hikvision DVR (DVR Proxy Port — active SSH NIC excluded):",
			ifaces, defDVRNIC, excludeNIC,
		)
		if err != nil {
			return err
		}
		if w.sshIface != "" && dvrNIC == w.sshIface {
			fmt.Fprintf(w.opts.Out, "%s %s is carrying your active SSH session — please choose a different spare NIC.\n", w.red("✗"), dvrNIC)
			continue
		}
		dp.Interface = dvrNIC
		break
	}

	dvrVLAN, err := w.promptInt("802.1Q VLAN ID on the DVR port (0 = untagged direct cable, or 1-4094)", dp.VLANID, 0, 4094)
	if err != nil {
		return err
	}
	dp.VLANID = dvrVLAN

	addrChoice, err := w.selectMenu("How should the Hikvision DVR get its IP on this isolated port?", []string{
		"Built-in isolated DHCP server on DVR NIC (10.72.16.1/24 -> assigns DVR 10.72.16.10)  [Recommended if DVR uses DHCP]",
		fmt.Sprintf("Keep DVR's existing hardcoded IP (%s) via conflict-free /32 host route  [Zero changes on Hikvision!]", cfg.DVR.Host),
		"Custom static isolated subnet (e.g. 10.72.16.1/24 -> DVR 10.72.16.10)",
	}, 1)
	if err != nil {
		return err
	}

	switch addrChoice {
	case 1:
		dp.DHCP = true
		dp.HostRouteOnly = false
		dp.LocalCIDR = "10.72.16.1/24"
		cfg.DVR.Host = "10.72.16.10"
		fmt.Fprintf(w.opts.Out, "  %s CameraSplit will run an isolated DHCP server strictly on %s giving the DVR %s.\n",
			w.green("✓"), dp.EffectiveInterface(), w.cyan(cfg.DVR.Host))
	case 2:
		dp.DHCP = false
		dp.HostRouteOnly = true
		dvrIP, err := w.promptIPv4("Hikvision DVR's current hardcoded IP", cfg.DVR.Host)
		if err != nil {
			return err
		}
		cfg.DVR.Host = dvrIP
		peerIP := suggestPeerIP(dvrIP)
		localIP, err := w.promptIPv4("Server IP to assign on the DVR port (same /24 as DVR, routed as /32)", peerIP)
		if err != nil {
			return err
		}
		dp.LocalCIDR = localIP + "/32"
		fmt.Fprintf(w.opts.Out, "  %s Traffic to %s will route exclusively out %s (zero conflict with UDM LAN).\n",
			w.green("✓"), w.cyan(dvrIP), dp.EffectiveInterface())
	case 3:
		dp.DHCP = false
		dp.HostRouteOnly = false
		cidr, err := w.promptCIDR("Server IP/CIDR on the DVR port", fallbackStr(dp.LocalCIDR, "10.72.16.1/24"))
		if err != nil {
			return err
		}
		dp.LocalCIDR = cidr
		dvrIP, err := w.promptIPv4("Hikvision DVR static IP in that subnet", cfg.DVR.Host)
		if err != nil {
			return err
		}
		cfg.DVR.Host = dvrIP
	}

	webProxy, err := w.promptYesNo("Expose Hikvision DVR Admin Web UI on your UDM LAN via reverse proxy (:8091 -> DVR :80)?", true)
	if err != nil {
		return err
	}
	if webProxy {
		port, err := w.promptInt("DVR Admin Web Proxy port", 8091, 1, 65535)
		if err != nil {
			return err
		}
		dp.WebProxyListen = fmt.Sprintf(":%d", port)
	} else {
		dp.WebProxyListen = ""
	}
	return nil
}

func (w *Wizard) selectHostInterface(title string, ifaces []map[string]string, defIface, excludeIface string) (name, subnet, ip string, err error) {
	var filtered []map[string]string
	for _, iface := range ifaces {
		if excludeIface != "" && iface["name"] == excludeIface {
			continue
		}
		filtered = append(filtered, iface)
	}
	if len(filtered) == 0 {
		name, err = w.promptString(title+" (run `ip -br link` to check)", fallbackStr(defIface, "eno1"), false)
		return name, "", "", err
	}

	options := make([]string, 0, len(filtered)+1)
	defaultIdx := 1
	for i, iface := range filtered {
		linkTag := "NO LINK"
		if iface["carrier"] == "up" {
			linkTag = w.green("LINK UP")
		} else if iface["state"] == "down" {
			linkTag = w.dim("ADMIN DOWN")
		}
		addr := iface["cidr"]
		if addr == "" {
			addr = "(unassigned)"
		}
		label := fmt.Sprintf("%-10s  [%s]  IP %-18s  MAC %s", iface["name"], linkTag, addr, iface["mac"])
		if w.sshIface != "" && iface["name"] == w.sshIface {
			label += "  [ACTIVE SSH - UDM DHCP]"
		}
		if iface["name"] == defIface {
			label += "  [Default]"
			defaultIdx = i + 1
		}
		options = append(options, label)
	}
	options = append(options, "Enter interface name manually")

	choice, err := w.selectMenu(title, options, defaultIdx)
	if err != nil {
		return "", "", "", err
	}
	if choice <= len(filtered) {
		sel := filtered[choice-1]
		return sel["name"], sel["subnet"], sel["ip"], nil
	}
	name, err = w.promptString("Ethernet interface name", fallbackStr(defIface, "eno1"), false)
	return name, "", "", err
}

func suggestPeerIP(dvrIP string) string {
	ip := net.ParseIP(dvrIP).To4()
	if ip == nil {
		return "192.168.1.254"
	}
	peer := make(net.IP, 4)
	copy(peer, ip)
	if peer[3] != 254 {
		peer[3] = 254
	} else {
		peer[3] = 253
	}
	return peer.String()
}

func (w *Wizard) configureServices(cfg *config.Config) error {
	authChoice, err := w.selectMenu("ONVIF adoption credentials for UniFi Protect:", []string{
		"Use the same username & password as the Hikvision DVR  [Recommended]",
		"Set a separate ONVIF username & password",
		"Passthrough (accept any ONVIF login; DVR still checks RTSP login)",
	}, 1)
	if err != nil {
		return err
	}
	switch authChoice {
	case 1:
		cfg.ONVIF.AuthMode = config.AuthModeValidate
		cfg.ONVIF.Username = ""
		cfg.ONVIF.Password = ""
	case 2:
		cfg.ONVIF.AuthMode = config.AuthModeValidate
		u, err := w.promptString("ONVIF username for UniFi Protect", fallbackStr(cfg.ONVIF.Username, "unifi"), false)
		if err != nil {
			return err
		}
		p, err := w.promptPassword("ONVIF password for UniFi Protect", cfg.ONVIF.Password != "")
		if err != nil {
			return err
		}
		cfg.ONVIF.Username = u
		if p != "" {
			cfg.ONVIF.Password = p
		}
	case 3:
		cfg.ONVIF.AuthMode = config.AuthModePassthrough
	}

	rtspChoice, err := w.selectMenu("RTSP proxy engine:", []string{
		"Zero-Copy TCP Passthrough (fastest, ~15-25 MB RAM for all 16 streams)  [Recommended]",
		"RTSP URI Rewrite Mode (/chN/main -> /Streaming/Channels/N01)",
	}, 1)
	if err != nil {
		return err
	}
	if rtspChoice == 2 {
		cfg.RTSP.Mode = config.RTSPModeRewrite
	} else {
		cfg.RTSP.Mode = config.RTSPModePassthrough
	}

	webOn, err := w.promptYesNo("Enable embedded Web Dashboard (16-camera matrix, live diagnostics)?", true)
	if err != nil {
		return err
	}
	cfg.Web.Enabled = webOn
	if webOn {
		webPort, err := w.promptInt("Web Dashboard port", 8090, 1, 65535)
		if err != nil {
			return err
		}
		cfg.Web.Listen = fmt.Sprintf(":%d", webPort)
	}
	return nil
}

func (w *Wizard) printSummary(cfg *config.Config) {
	enabled := 0
	var firstCam, lastCam *config.ChannelConfig
	for i := range cfg.Channels {
		if cfg.Channels[i].Enabled {
			enabled++
			if firstCam == nil {
				firstCam = &cfg.Channels[i]
			}
			lastCam = &cfg.Channels[i]
		}
	}

	fmt.Fprintf(w.opts.Out, "  DVR Source      : %s @ %s (HTTP :%d, RTSP :%d, user=%s)\n",
		cfg.DVR.Model, cfg.DVR.Host, cfg.DVR.HTTPPort, cfg.DVR.RTSPPort, cfg.DVR.Username)
	if cfg.Network.DVRPort.Enabled {
		dp := cfg.Network.DVRPort
		fmt.Fprintf(w.opts.Out, "  DVR Proxy Port  : %s (%s, DHCP=%v, /32-route=%v)\n",
			dp.EffectiveInterface(), dp.LocalCIDR, dp.DHCP, dp.HostRouteOnly)
		if dp.WebProxyListen != "" {
			fmt.Fprintf(w.opts.Out, "  DVR Admin Proxy : http://%s%s -> http://%s:%d\n",
				w.opts.PrimaryIP(), dp.WebProxyListen, cfg.DVR.Host, cfg.DVR.HTTPPort)
		}
	}
	fmt.Fprintf(w.opts.Out, "  Motion Bridge   : %v\n", cfg.DVR.MotionEvents)
	fmt.Fprintf(w.opts.Out, "  Network Mode    : %s (WS-Discovery: %v)\n", cfg.Network.Mode, cfg.Network.WSDiscovery)
	if cfg.Network.Mode == config.NetworkModeMacVLAN && firstCam != nil && lastCam != nil {
		if w.sshIface != "" && cfg.Network.Interface != "" && cfg.Network.Interface != w.sshIface {
			fmt.Fprintf(w.opts.Out, "  Management NIC  : %s (%s — normal UDM DHCP, untouched)\n", w.sshIface, w.sshIP)
			fmt.Fprintf(w.opts.Out, "  Camera NIC      : %s (%s, gw %s)\n",
				cfg.Network.EffectiveUplinkInterface(), cfg.Network.MacVLAN.Subnet, cfg.Network.MacVLAN.Gateway)
		} else {
			fmt.Fprintf(w.opts.Out, "  Uplink NIC      : %s (%s, gw %s)\n",
				cfg.Network.EffectiveUplinkInterface(), cfg.Network.MacVLAN.Subnet, cfg.Network.MacVLAN.Gateway)
		}
		fmt.Fprintf(w.opts.Out, "  Virtual Cameras : %d enabled (%s:%d -> %s:%d)\n",
			enabled, firstCam.BindIP, firstCam.ONVIFPort, lastCam.BindIP, lastCam.ONVIFPort)
	} else if firstCam != nil && lastCam != nil {
		adv := cfg.AdvertiseIPForChannel(*firstCam)
		fmt.Fprintf(w.opts.Out, "  Virtual Cameras : %d enabled (%s:%d -> %s:%d)\n",
			enabled, adv, firstCam.ONVIFPort, adv, lastCam.ONVIFPort)
	}
	fmt.Fprintf(w.opts.Out, "  ONVIF Auth      : %s | RTSP Proxy: %s\n", cfg.ONVIF.AuthMode, cfg.RTSP.Mode)
	if cfg.Web.Enabled {
		fmt.Fprintf(w.opts.Out, "  Web Dashboard   : http://%s%s\n", w.opts.PrimaryIP(), cfg.Web.Listen)
	}
	fmt.Fprintln(w.opts.Out)
}

func (w *Wizard) offerSystemApply(cfg *config.Config) {
	if !w.opts.IsRoot {
		fmt.Fprintln(w.opts.Out)
		fmt.Fprintln(w.opts.Out, w.bold("Next steps to run as a background service on this Linux box:"))
		if cfg.NeedsNetworkSetup() {
			fmt.Fprintf(w.opts.Out, "  sudo %s net setup --config %s\n", w.opts.BinaryPath, w.opts.ConfigPath)
		}
		fmt.Fprintf(w.opts.Out, "  sudo %s net systemd --binary %s --config %s | sudo tee /etc/systemd/system/camerasplit.service >/dev/null\n",
			w.opts.BinaryPath, w.opts.BinaryPath, w.opts.ConfigPath)
		fmt.Fprintln(w.opts.Out, "  sudo systemctl daemon-reload && sudo systemctl enable --now camerasplit")
		fmt.Fprintf(w.opts.Out, "\nOr test interactively right now:\n  %s serve --config %s\n", w.opts.BinaryPath, w.opts.ConfigPath)
		return
	}

	fmt.Fprintln(w.opts.Out)
	cutoverChoice, err := w.selectMenu("How would you like to complete cutover? (Your Management DHCP / SSH port is untouched either way)", []string{
		"Go live NOW — bring up camera interfaces & start camerasplit.service  [Recommended if UDM DHCP pool is already clear]",
		"Stage for UDM cutover — install & enable systemd service WITHOUT starting MacVLAN yet (finish UDM switch port / DHCP changes first)",
		"Save config only (I will start camerasplit manually later)",
	}, 1)
	if err != nil {
		return
	}

	switch cutoverChoice {
	case 1:
		if cfg.NeedsNetworkSetup() {
			if err := w.opts.SetupNetFn(cfg); err != nil {
				fmt.Fprintf(w.opts.Out, "%s Linux network setup failed: %v\n", w.red("✗"), err)
			} else {
				fmt.Fprintf(w.opts.Out, "%s Native Linux interfaces & routes configured (Management DHCP / SSH preserved).\n", w.green("✓"))
			}
		}
		// Release the temporary Step 2 DVR admin web proxy so camerasplit.service can bind cleanly.
		w.closeTempWebProxy()
		if err := w.opts.InstallSvcFn(w.opts.BinaryPath, w.opts.ConfigPath, cfg.NeedsNetworkSetup()); err != nil {
			fmt.Fprintf(w.opts.Out, "%s systemd install failed: %v\n", w.red("✗"), err)
		} else {
			fmt.Fprintf(w.opts.Out, "%s camerasplit.service is enabled and running!\n", w.green("✓"))
			if cfg.Web.Enabled {
				fmt.Fprintf(w.opts.Out, "\n  Open Web Dashboard : %s\n", w.cyan(fmt.Sprintf("http://%s%s", w.opts.PrimaryIP(), cfg.Web.Listen)))
			}
			if cfg.Network.DVRPort.Enabled && cfg.Network.DVRPort.WebProxyListen != "" {
				fmt.Fprintf(w.opts.Out, "  Open DVR Admin UI  : %s\n", w.cyan(fmt.Sprintf("http://%s%s", w.opts.PrimaryIP(), cfg.Network.DVRPort.WebProxyListen)))
			}
			fmt.Fprintln(w.opts.Out, "  View live logs     : journalctl -u camerasplit -f")
			fmt.Fprintln(w.opts.Out, "  Re-run wizard      : sudo camerasplit setup")
		}
	case 2:
		if err := w.opts.StageSvcFn(w.opts.BinaryPath, w.opts.ConfigPath, cfg.NeedsNetworkSetup()); err != nil {
			fmt.Fprintf(w.opts.Out, "%s systemd staging failed: %v\n", w.red("✗"), err)
		} else {
			fmt.Fprintf(w.opts.Out, "%s camerasplit.service is installed & enabled (NOT started yet).\n\n", w.green("✓"))
			fmt.Fprintln(w.opts.Out, w.bold("Finish these UDM steps, then flip the switch:"))
			if w.sshIface != "" && cfg.Network.Interface != "" && cfg.Network.Interface != w.sshIface {
				fmt.Fprintf(w.opts.Out, "  1. Management NIC (%s / %s) stays on normal DHCP (Fixed IP optional).\n", w.sshIface, w.opts.PrimaryIP())
				fmt.Fprintf(w.opts.Out, "  2. On the switch/UDM port for Camera NIC (%s), assign your Camera VLAN with Port Isolation OFF and MAC Filter OFF.\n", cfg.Network.Interface)
			} else {
				fmt.Fprintf(w.opts.Out, "  1. Reserve Fixed IP %s for this box in UniFi Network.\n", w.opts.PrimaryIP())
				if cfg.Network.VLANID > 0 {
					fmt.Fprintf(w.opts.Out, "  2. On this box's UDM switch port, keep Native VLAN untagged and tag VLAN %d.\n", cfg.Network.VLANID)
				}
			}
			if cfg.Network.Mode == config.NetworkModeMacVLAN && len(cfg.Channels) > 0 {
				fmt.Fprintf(w.opts.Out, "  3. Shrink UDM DHCP range on %s so %s - %s is outside DHCP.\n",
					cfg.Network.MacVLAN.Subnet, cfg.Channels[0].BindIP, cfg.Channels[len(cfg.Channels)-1].BindIP)
			}
			fmt.Fprintf(w.opts.Out, "  4. Start CameraSplit:  %s\n", w.cyan("sudo systemctl start camerasplit"))
		}
	case 3:
		fmt.Fprintf(w.opts.Out, "Config saved. Start anytime with: sudo %s serve --config %s\n", w.opts.BinaryPath, w.opts.ConfigPath)
	}
}

// --- Interactive prompt helpers ---

func (w *Wizard) selectMenu(prompt string, options []string, defaultChoice int) (int, error) {
	fmt.Fprintln(w.opts.Out, w.bold(prompt))
	for i, opt := range options {
		num := fmt.Sprintf("  %d)", i+1)
		if i+1 == defaultChoice {
			fmt.Fprintf(w.opts.Out, "%s %s\n", w.cyan(num), opt)
		} else {
			fmt.Fprintf(w.opts.Out, "%s %s\n", num, opt)
		}
	}
	for {
		fmt.Fprintf(w.opts.Out, "Select [1-%d] (default %d): ", len(options), defaultChoice)
		line, err := w.readLine()
		if err != nil {
			return 0, err
		}
		if line == "" {
			return defaultChoice, nil
		}
		n, convErr := strconv.Atoi(line)
		if convErr == nil && n >= 1 && n <= len(options) {
			return n, nil
		}
		fmt.Fprintf(w.opts.Out, "%s Please enter a number between 1 and %d.\n", w.yellow("!"), len(options))
	}
}

func (w *Wizard) promptString(label, def string, allowEmpty bool) (string, error) {
	for {
		if def != "" {
			fmt.Fprintf(w.opts.Out, "%s [%s]: ", label, def)
		} else {
			fmt.Fprintf(w.opts.Out, "%s: ", label)
		}
		line, err := w.readLine()
		if err != nil {
			return "", err
		}
		if line == "" {
			if def != "" || allowEmpty {
				return def, nil
			}
			fmt.Fprintln(w.opts.Out, w.yellow("Value cannot be empty."))
			continue
		}
		return line, nil
	}
}

func (w *Wizard) promptInt(label string, def, minVal, maxVal int) (int, error) {
	for {
		fmt.Fprintf(w.opts.Out, "%s [%d]: ", label, def)
		line, err := w.readLine()
		if err != nil {
			return 0, err
		}
		if line == "" {
			return def, nil
		}
		n, convErr := strconv.Atoi(line)
		if convErr == nil && n >= minVal && n <= maxVal {
			return n, nil
		}
		fmt.Fprintf(w.opts.Out, "%s Enter a number between %d and %d.\n", w.yellow("!"), minVal, maxVal)
	}
}

func (w *Wizard) promptIPv4(label, def string) (string, error) {
	for {
		val, err := w.promptString(label, def, false)
		if err != nil {
			return "", err
		}
		if ip := net.ParseIP(val); ip != nil && ip.To4() != nil {
			return ip.To4().String(), nil
		}
		fmt.Fprintf(w.opts.Out, "%s %q is not a valid IPv4 address.\n", w.yellow("!"), val)
	}
}

func (w *Wizard) promptCIDR(label, def string) (string, error) {
	for {
		val, err := w.promptString(label, def, false)
		if err != nil {
			return "", err
		}
		if _, ipNet, parseErr := net.ParseCIDR(val); parseErr == nil {
			return ipNet.String(), nil
		}
		fmt.Fprintf(w.opts.Out, "%s %q is not a valid CIDR subnet (example: 192.168.1.0/24).\n", w.yellow("!"), val)
	}
}

func (w *Wizard) promptYesNo(label string, defYes bool) (bool, error) {
	hint := "[Y/n]"
	if !defYes {
		hint = "[y/N]"
	}
	for {
		fmt.Fprintf(w.opts.Out, "%s %s: ", label, hint)
		line, err := w.readLine()
		if err != nil {
			return false, err
		}
		low := strings.ToLower(strings.TrimSpace(line))
		if low == "" {
			return defYes, nil
		}
		if low == "y" || low == "yes" {
			return true, nil
		}
		if low == "n" || low == "no" {
			return false, nil
		}
		fmt.Fprintln(w.opts.Out, w.yellow("Please answer y or n."))
	}
}

func (w *Wizard) promptPassword(label string, hasExisting bool) (string, error) {
	if hasExisting {
		fmt.Fprintf(w.opts.Out, "%s [Enter to keep existing]: ", label)
	} else {
		fmt.Fprintf(w.opts.Out, "%s: ", label)
	}
	if w.opts.IsTTY {
		if f, ok := w.opts.In.(*os.File); ok {
			b, err := term.ReadPassword(int(f.Fd()))
			fmt.Fprintln(w.opts.Out)
			if err != nil {
				return "", err
			}
			return strings.TrimSpace(string(b)), nil
		}
	}
	return w.readLine()
}

func (w *Wizard) readLine() (string, error) {
	line, err := w.reader.ReadString('\n')
	if err != nil && len(line) == 0 {
		return "", err
	}
	return strings.TrimSpace(line), nil
}

// --- Pure utility helpers ---

func parseChannelList(input string) []int {
	var ids []int
	for _, part := range strings.Split(input, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		if dash := strings.IndexByte(part, '-'); dash > 0 {
			a, err1 := strconv.Atoi(strings.TrimSpace(part[:dash]))
			b, err2 := strconv.Atoi(strings.TrimSpace(part[dash+1:]))
			if err1 == nil && err2 == nil && a >= 1 && b >= a && b <= config.MaxChannels {
				for i := a; i <= b; i++ {
					ids = append(ids, i)
				}
			}
			continue
		}
		if n, err := strconv.Atoi(part); err == nil && n >= 1 && n <= config.MaxChannels {
			ids = append(ids, n)
		}
	}
	return ids
}

func offsetIPv4(startIP string, offset int) string {
	ip := net.ParseIP(startIP).To4()
	if ip == nil {
		return startIP
	}
	out := make(net.IP, 4)
	val := binary.BigEndian.Uint32(ip) + uint32(offset)
	binary.BigEndian.PutUint32(out, val)
	return out.String()
}

func guessGatewayFromSubnet(cidr string) string {
	_, ipNet, err := net.ParseCIDR(cidr)
	if err != nil {
		return "192.168.1.1"
	}
	base := ipNet.IP.To4()
	if base == nil {
		return "192.168.1.1"
	}
	gw := make(net.IP, 4)
	copy(gw, base)
	gw[3]++
	return gw.String()
}

func isIPInCIDR(ipStr, cidr string) bool {
	ip := net.ParseIP(strings.TrimSpace(ipStr)).To4()
	if ip == nil {
		return false
	}
	_, ipNet, err := net.ParseCIDR(strings.TrimSpace(cidr))
	if err != nil {
		return false
	}
	return ipNet.Contains(ip)
}

func checkIPRangeConflict(startIP string, count int, hostIP, dvrHost, gateway string) string {
	ip := net.ParseIP(startIP).To4()
	if ip == nil {
		return ""
	}
	startVal := binary.BigEndian.Uint32(ip)
	endVal := startVal + uint32(count-1)
	check := func(name, candidate string) string {
		c := net.ParseIP(candidate).To4()
		if c == nil {
			return ""
		}
		v := binary.BigEndian.Uint32(c)
		if v >= startVal && v <= endVal {
			return fmt.Sprintf("camera range overlaps with %s (%s)", name, candidate)
		}
		return ""
	}
	if m := check("this Linux box", hostIP); m != "" {
		return m
	}
	if m := check("your Hikvision DVR", dvrHost); m != "" {
		return m
	}
	if m := check("your LAN gateway", gateway); m != "" {
		return m
	}
	return ""
}

func truncate(s string, max int) string {
	if len(s) <= max {
		return s
	}
	if max <= 3 {
		return s[:max]
	}
	return s[:max-3] + "..."
}

func fallbackStr(val, def string) string {
	if strings.TrimSpace(val) != "" {
		return val
	}
	return def
}

// probeDVRTCP runs a fast 2-second TCP connect check against the DVR's HTTP/ISAPI port
// so the wizard doesn't ask for credentials when the DVR cannot be reached yet.
func probeDVRTCP(ctx context.Context, host string, httpPort int) error {
	d := net.Dialer{Timeout: 2 * time.Second}
	conn, err := d.DialContext(ctx, "tcp", net.JoinHostPort(strings.TrimSpace(host), strconv.Itoa(httpPort)))
	if err != nil {
		return err
	}
	_ = conn.Close()
	return nil
}

// bootstrapDVRDHCP runs CameraSplit's isolated SO_BINDTODEVICE DHCPv4 server briefly during Step 2
// so a directly-attached Hikvision DVR with DHCP enabled receives its IP (e.g. 10.72.16.10) immediately
// before Step 3 runs live ISAPI auto-discovery. Waits up to 5 minutes or until Ctrl+C is pressed.
func bootstrapDVRDHCP(ctx context.Context, cfg *config.Config, out io.Writer) (bool, string, error) {
	// If the DVR already holds its lease from an earlier run, skip waiting immediately.
	if probeDVRTCP(ctx, cfg.DVR.Host, cfg.DVR.HTTPPort) == nil {
		return true, "already online", nil
	}

	dp := cfg.Network.DVRPort
	srvIP, subnet, err := net.ParseCIDR(strings.TrimSpace(dp.LocalCIDR))
	if err != nil || srvIP == nil {
		return false, "", fmt.Errorf("invalid DVR port local_cidr %q", dp.LocalCIDR)
	}
	leaseIP := net.ParseIP(strings.TrimSpace(cfg.DVR.Host)).To4()
	if leaseIP == nil {
		return false, "", fmt.Errorf("invalid DVR lease IP %q", cfg.DVR.Host)
	}

	quietLogger := slog.New(slog.NewTextHandler(io.Discard, nil))
	dhcpSrv, err := dvrport.NewDHCPServer(dvrport.DHCPConfig{
		Interface: dp.EffectiveInterface(),
		ServerIP:  srvIP,
		Subnet:    subnet,
		LeaseIP:   leaseIP,
	}, quietLogger)
	if err != nil {
		return false, "", err
	}

	const maxWait = 5 * time.Minute
	sigCtx, stopSig := signal.NotifyContext(ctx, os.Interrupt)
	defer stopSig()
	dhcpCtx, cancel := context.WithTimeout(sigCtx, maxWait)
	defer cancel()

	if err := dhcpSrv.Start(dhcpCtx); err != nil {
		return false, "", err
	}
	defer dhcpSrv.Stop()

	started := time.Now()
	pollTicker := time.NewTicker(250 * time.Millisecond)
	defer pollTicker.Stop()
	statusTicker := time.NewTicker(5 * time.Second)
	defer statusTicker.Stop()
	printedStatus := false

	clearStatusLine := func() {
		if printedStatus && out != nil {
			fmt.Fprintln(out)
		}
	}

	for {
		select {
		case <-dhcpCtx.Done():
			clearStatusLine()
			return false, "", nil
		case <-statusTicker.C:
			if out != nil {
				elapsed := time.Since(started).Round(time.Second)
				fmt.Fprintf(out, "\r  Still listening on %s for DVR DHCP request... (%s / 5m0s — Ctrl+C to skip)   ",
					dp.EffectiveInterface(), elapsed)
				printedStatus = true
			}
		case <-pollTicker.C:
			st := dhcpSrv.Stats()
			if st.LeasesServed > 0 {
				clearStatusLine()
				// Give the DVR's TCP/IP stack a brief moment to apply the newly ACKed IP.
				time.Sleep(600 * time.Millisecond)
				return true, st.LastClientMAC, nil
			}
		}
	}
}

func (w *Wizard) ensureTempWebProxy(cfg *config.Config) {
	w.closeTempWebProxy()
	dp := cfg.Network.DVRPort
	if !dp.Enabled || strings.TrimSpace(dp.WebProxyListen) == "" {
		return
	}
	hostIP := w.sshIP
	if hostIP == "" {
		hostIP = w.opts.PrimaryIP()
	}
	proxyURL := fmt.Sprintf("http://%s%s", hostIP, dp.WebProxyListen)

	stopFn, err := w.opts.StartDVRWebProxyFn(cfg)
	if err != nil {
		if strings.Contains(strings.ToLower(err.Error()), "address already in use") {
			fmt.Fprintf(w.opts.Out, "  %s DVR Admin Web UI Proxy is already live at %s -> http://%s:%d\n",
				w.green("✓"), w.cyan(proxyURL), cfg.DVR.Host, cfg.DVR.HTTPPort)
			return
		}
		fmt.Fprintf(w.opts.Out, "  %s Could not start temporary DVR web proxy on %s: %v\n",
			w.yellow("!"), dp.WebProxyListen, err)
		return
	}
	w.stopTempWebProxy = stopFn
	fmt.Fprintf(w.opts.Out, "  %s DVR Admin Web UI Proxy is LIVE right now: %s -> http://%s:%d\n",
		w.green("✓"), w.cyan(proxyURL), cfg.DVR.Host, cfg.DVR.HTTPPort)
	fmt.Fprintln(w.opts.Out, "    Open it in your browser now to verify your DVR password (or check H.264 settings) before Step 3!")
}

func (w *Wizard) closeTempWebProxy() {
	if w.stopTempWebProxy != nil {
		fn := w.stopTempWebProxy
		w.stopTempWebProxy = nil
		fn()
	}
}

func startWizardDVRWebProxy(cfg *config.Config) (func(), error) {
	dp := cfg.Network.DVRPort
	quietLogger := slog.New(slog.NewTextHandler(io.Discard, nil))
	wp, err := dvrport.NewWebProxy(dp.WebProxyListen, cfg.DVR.Host, cfg.DVR.HTTPPort, quietLogger)
	if err != nil {
		return nil, err
	}
	if err := wp.Start(); err != nil {
		return nil, err
	}
	return func() {
		stopCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = wp.Stop(stopCtx)
	}, nil
}
