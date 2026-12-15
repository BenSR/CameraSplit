package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/BenSR/CameraSplit/internal/config"
	"github.com/BenSR/CameraSplit/internal/hikvision"
	"github.com/BenSR/CameraSplit/internal/manager"
	"github.com/BenSR/CameraSplit/internal/network"
	"github.com/BenSR/CameraSplit/internal/web"
	"github.com/BenSR/CameraSplit/internal/wizard"
)

var version = "1.5.1"

func main() {
	if len(os.Args) < 2 {
		printUsage()
		os.Exit(1)
	}

	cmd := os.Args[1]
	args := os.Args[2:]

	var err error
	switch cmd {
	case "setup", "configure", "config":
		err = runSetup(args)
	case "serve":
		err = runServe(args)
	case "init":
		err = runInit(args)
	case "discover":
		err = runDiscover(args)
	case "net":
		err = runNet(args)
	case "validate":
		err = runValidate(args)
	case "version", "--version", "-v":
		fmt.Printf("camerasplit %s\n", version)
		return
	case "help", "--help", "-h":
		printUsage()
		return
	default:
		fmt.Fprintf(os.Stderr, "Unknown command: %s\n\n", cmd)
		printUsage()
		os.Exit(1)
	}

	if err != nil {
		if errors.Is(err, wizard.ErrCancelled) {
			fmt.Println("Setup cancelled.")
			return
		}
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		os.Exit(1)
	}
}

func printUsage() {
	fmt.Printf(`CameraSplit %s — Multi-Channel Hikvision DVR/NVR to UniFi Protect Virtual ONVIF Splitter
Native bare-metal Linux binary (no Docker required; supports 1-256 channels).

Usage:
  camerasplit <command> [flags]

Commands:
  setup       Interactive menu-driven setup wizard (recommended — no flags to memorize)
  serve       Start all virtual ONVIF cameras, RTSP/snapshot proxies, WS-Discovery, and Web UI
  init        Non-interactive config generator (--channels N or --discover)
  discover    Query a Hikvision DVR/NVR via ISAPI to inspect channels, resolutions, and H.264/H.265 status
  net         Manage native Linux MacVLAN interfaces, DVR proxy NIC, VLANs, routing, and systemd unit
                net setup    [--config ...]  Configure DVR proxy port, VLANs, MacVLANs + routes (needs root/CAP_NET_ADMIN)
                net dvr-port [--config ...]  Bring up ONLY the isolated DVR proxy port (SSH uplink untouched)
                net teardown [--config ...]  Remove CameraSplit MacVLAN/VLAN interfaces + routes
                net script   [--config ...]  Print the exact idempotent Linux setup script
                net status   [--config ...]  Inspect live OS interface health
                net systemd  [--config ...]  Print a ready-to-install systemd service unit
  validate    Validate a YAML configuration file for MAC/UUID/port/subnet conflicts
  version     Print version information

Examples:
  sudo camerasplit setup
  camerasplit setup --config ./camerasplit.yaml
  camerasplit serve --config /etc/camerasplit/camerasplit.yaml
`, version)
}

func runSetup(args []string) error {
	fs := flag.NewFlagSet("setup", flag.ExitOnError)
	defaultCfg := "camerasplit.yaml"
	isRoot := os.Geteuid() == 0
	if isRoot {
		defaultCfg = "/etc/camerasplit/camerasplit.yaml"
	}
	cfgPath := fs.String("config", defaultCfg, "Path to save/edit YAML configuration file")
	if err := fs.Parse(args); err != nil {
		return err
	}
	w := wizard.New(wizard.Options{
		ConfigPath: *cfgPath,
		IsRoot:     isRoot,
	})
	_, err := w.Run(context.Background())
	return err
}

func newLogger(debug bool) *slog.Logger {
	level := slog.LevelInfo
	if debug {
		level = slog.LevelDebug
	}
	return slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: level}))
}

func runServe(args []string) error {
	fs := flag.NewFlagSet("serve", flag.ExitOnError)
	cfgPath := fs.String("config", "camerasplit.yaml", "Path to YAML configuration file")
	autoInit := fs.Bool("auto-init", false, "Create a default 16-channel DS-7216HUHI-K2 config if missing")
	debug := fs.Bool("debug", false, "Enable verbose debug logging")
	if err := fs.Parse(args); err != nil {
		return err
	}

	logger := newLogger(*debug)

	cfg, err := config.Load(*cfgPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) && *autoInit {
			logger.Info("Config file not found; generating default 16-channel DS-7216HUHI-K2 config", "path", *cfgPath)
			cfg = config.DefaultDS7216Config("192.168.1.64", "admin", "", 16)
			if saveErr := config.Save(*cfgPath, cfg); saveErr != nil {
				return saveErr
			}
		} else {
			return fmt.Errorf("%w (run `camerasplit init --out %s` to create one)", err, *cfgPath)
		}
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	mgr := manager.New(cfg, *cfgPath, version, logger)
	if err := mgr.Start(ctx); err != nil {
		return err
	}

	var webSrv *web.Server
	if cfg.Web.Enabled {
		webSrv = web.NewServer(cfg.Web.Listen, mgr, ctx, logger)
		if err := webSrv.Start(); err != nil {
			logger.Warn("Failed to start Web UI (virtual cameras are still running)", "error", err)
			webSrv = nil
		}
	}

	printStartupSummary(mgr, webSrv)

	sigCh := make(chan os.Signal, 2)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP)

	for {
		sig := <-sigCh
		if sig == syscall.SIGHUP {
			logger.Info("Received SIGHUP — reloading configuration", "path", *cfgPath)
			reloaded, err := config.Load(*cfgPath)
			if err != nil {
				logger.Error("Config reload failed; keeping active config", "error", err)
				continue
			}
			if err := mgr.UpdateConfig(ctx, reloaded, false); err != nil {
				logger.Error("Live camera reload failed", "error", err)
				continue
			}
			printStartupSummary(mgr, webSrv)
			continue
		}

		logger.Info("Shutting down CameraSplit...", "signal", sig.String())
		shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 5*time.Second)
		if webSrv != nil {
			_ = webSrv.Stop(shutdownCtx)
		}
		mgr.Stop(shutdownCtx)
		shutdownCancel()
		return nil
	}
}

func printStartupSummary(mgr *manager.Manager, webSrv *web.Server) {
	st := mgr.Status()
	fmt.Println()
	fmt.Printf("=== CameraSplit %s Running (%s | mode=%s | %d/%d cameras online) ===\n",
		st.Version, st.DVRModel, st.NetworkMode, st.RunningChannels, st.EnabledChannels)
	if webSrv != nil {
		fmt.Printf("Web Dashboard : http://%s%s\n", st.AdvertiseIP, portSuffix(webSrv.Addr()))
	}
	fmt.Printf("Upstream DVR  : %s (Motion Bridge: %v, WS-Discovery: %v)\n",
		st.DVRHost, st.AlertStreamOn, st.WSDiscoveryOn)
	if st.DVRPort.Enabled {
		fmt.Printf("DVR Proxy Port: %s (%s, DHCP=%v)\n", st.DVRPort.Interface, st.DVRPort.LocalCIDR, st.DVRPort.DHCP.Running)
		if st.DVRPort.WebProxyURL != "" {
			fmt.Printf("DVR Admin UI  : %s\n", st.DVRPort.WebProxyURL)
		}
	}
	fmt.Println()

	tw := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "CH\tNAME\tSTATUS\tUNIFI ADOPT (IP:PORT)\tVIRTUAL MAC\tMAIN RTSP")
	for _, cam := range st.Cameras {
		state := "OFF"
		if cam.Enabled && cam.Running {
			state = "ONLINE"
		} else if cam.Enabled {
			state = "ERROR"
		}
		fmt.Fprintf(tw, "%02d\t%s\t%s\t%s\t%s\t%s\n",
			cam.ID, cam.Name, state, cam.AdoptTarget, cam.MAC, cam.MainRTSPURL)
	}
	_ = tw.Flush()
	fmt.Println()
}

func portSuffix(addr string) string {
	if idx := strings.LastIndex(addr, ":"); idx >= 0 {
		return addr[idx:]
	}
	return ":8090"
}

func runInit(args []string) error {
	fs := flag.NewFlagSet("init", flag.ExitOnError)
	outPath := fs.String("out", "camerasplit.yaml", "Output YAML path")
	dvrHost := fs.String("dvr-host", "192.168.1.64", "Hikvision DS-7216HUHI-K2 IP or hostname")
	dvrHTTP := fs.Int("dvr-http-port", 80, "DVR HTTP/ISAPI port")
	dvrRTSP := fs.Int("dvr-rtsp-port", 554, "DVR RTSP port")
	dvrUser := fs.String("dvr-user", "admin", "DVR username")
	dvrPass := fs.String("dvr-pass", "", "DVR password")
	channels := fs.Int("channels", 16, "Number of channels (default 16 for DS-7216HUHI-K2)")
	mode := fs.String("mode", config.NetworkModeMultiPort, "Network mode: multiport | macvlan | static_ips")
	iface := fs.String("iface", "", "Parent Linux Ethernet interface for MacVLAN (e.g. eno1)")
	subnet := fs.String("subnet", "", "MacVLAN subnet CIDR (e.g. 192.168.1.0/24)")
	gateway := fs.String("gateway", "", "MacVLAN gateway IP (e.g. 192.168.1.1)")
	ipStart := fs.String("ip-start", "", "First static IP for Channel 1 in MacVLAN mode (e.g. 192.168.1.201)")
	discover := fs.Bool("discover", false, "Auto-discover real channel names, resolutions, and codecs from DVR via ISAPI")
	if err := fs.Parse(args); err != nil {
		return err
	}

	cfg := config.DefaultDS7216Config(*dvrHost, *dvrUser, *dvrPass, *channels)
	cfg.DVR.HTTPPort = *dvrHTTP
	cfg.DVR.RTSPPort = *dvrRTSP
	cfg.Network.Mode = *mode
	if *iface != "" {
		cfg.Network.Interface = *iface
	} else if *mode == config.NetworkModeMacVLAN {
		cfg.Network.Interface = network.DetectDefaultInterface()
	}
	if *mode == config.NetworkModeMacVLAN {
		cfg.Network.MacVLAN = config.MacVLANConfig{
			Subnet:  *subnet,
			Gateway: *gateway,
			IPStart: *ipStart,
		}
		for i := range cfg.Channels {
			cfg.Channels[i].BindIP = ""
			cfg.Channels[i].ONVIFPort = 8000
			cfg.Channels[i].RTSPPort = 8554
		}
	}
	cfg.ApplyDefaults()

	if *discover {
		fmt.Printf("Connecting to Hikvision DVR at %s:%d via ISAPI...\n", *dvrHost, *dvrHTTP)
		client := hikvision.NewClient(*dvrHost, *dvrHTTP, *dvrRTSP, *dvrUser, *dvrPass, 10*time.Second)
		res, err := client.Discover(context.Background())
		if err != nil {
			return fmt.Errorf("DVR discovery failed: %w", err)
		}
		hikvision.ApplyDiscovery(cfg, res)
		printDiscoveryTable(res)
	}

	if err := config.Save(*outPath, cfg); err != nil {
		return err
	}
	fmt.Printf("Wrote configuration (%d channels, mode=%s) to %s\n", len(cfg.Channels), cfg.Network.Mode, *outPath)
	if cfg.Network.Mode == config.NetworkModeMacVLAN {
		fmt.Printf("Next steps:\n  sudo camerasplit net setup --config %s\n  camerasplit serve --config %s\n", *outPath, *outPath)
	} else {
		fmt.Printf("Next step:\n  camerasplit serve --config %s\n", *outPath)
	}
	return nil
}

func runDiscover(args []string) error {
	fs := flag.NewFlagSet("discover", flag.ExitOnError)
	dvrHost := fs.String("dvr-host", "", "Hikvision DVR IP address (required)")
	dvrHTTP := fs.Int("dvr-http-port", 80, "DVR HTTP/ISAPI port")
	dvrRTSP := fs.Int("dvr-rtsp-port", 554, "DVR RTSP port")
	dvrUser := fs.String("dvr-user", "admin", "DVR username")
	dvrPass := fs.String("dvr-pass", "", "DVR password")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *dvrHost == "" {
		return errors.New("--dvr-host is required")
	}
	client := hikvision.NewClient(*dvrHost, *dvrHTTP, *dvrRTSP, *dvrUser, *dvrPass, 10*time.Second)
	res, err := client.Discover(context.Background())
	if err != nil {
		return err
	}
	printDiscoveryTable(res)
	return nil
}

func printDiscoveryTable(res *hikvision.DiscoveryResult) {
	fmt.Printf("\nDVR Device: %s (Model: %s, FW: %s, S/N: %s)\n",
		res.Device.DeviceName, res.Device.Model, res.Device.FirmwareVersion, res.Device.SerialNumber)
	for _, w := range res.Warnings {
		fmt.Printf("  [WARN] %s\n", w)
	}
	fmt.Println()
	tw := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "CH\tNAME\tSIGNAL\tMAIN STREAM\tSUB STREAM\tCODEC / NOTES")
	for _, ch := range res.Channels {
		sig := "OK"
		if !ch.SignalPresent {
			sig = "NO VIDEO"
		}
		sub := "-"
		if ch.SubStream != nil {
			sub = fmt.Sprintf("%dx%d@%dfps", ch.SubStream.Width, ch.SubStream.Height, ch.SubStream.FPS)
		}
		note := ch.MainStream.Codec + " (UniFi OK)"
		if len(ch.Warnings) > 0 {
			note = "WARN: " + strings.Join(ch.Warnings, "; ")
		}
		fmt.Fprintf(tw, "%02d\t%s\t%s\t%dx%d@%dfps\t%s\t%s\n",
			ch.ID, ch.Name, sig, ch.MainStream.Width, ch.MainStream.Height, ch.MainStream.FPS, sub, note)
	}
	_ = tw.Flush()
	fmt.Println()
}

func runNet(args []string) error {
	if len(args) < 1 {
		return errors.New("usage: camerasplit net <setup|dvr-port|teardown|script|status|systemd> [--config camerasplit.yaml]")
	}
	sub := args[0]
	fs := flag.NewFlagSet("net "+sub, flag.ExitOnError)
	cfgPath := fs.String("config", "camerasplit.yaml", "Path to YAML configuration file")
	binPath := fs.String("binary", "/usr/local/bin/camerasplit", "Installed binary path (for systemd subcommand)")
	if err := fs.Parse(args[1:]); err != nil {
		return err
	}

	cfg, err := config.Load(*cfgPath)
	if err != nil {
		return err
	}

	switch sub {
	case "script":
		script, err := network.GenerateSetupScript(cfg)
		if err != nil {
			return err
		}
		fmt.Print(script)
		return nil
	case "setup":
		if err := network.ApplySetup(cfg); err != nil {
			return err
		}
		fmt.Println("Native Linux MacVLAN interfaces, ARP isolation, and policy routes configured.")
		return nil
	case "dvr-port":
		if err := network.ApplyDVRPortOnly(cfg); err != nil {
			return err
		}
		fmt.Printf("Isolated DVR proxy port %s configured (SSH uplink untouched).\n", cfg.Network.DVRPort.EffectiveInterface())
		return nil
	case "teardown":
		if err := network.ApplyTeardown(cfg); err != nil {
			return err
		}
		fmt.Println("CameraSplit MacVLAN interfaces and policy routes removed.")
		return nil
	case "status":
		statuses, err := network.CheckStatus(cfg)
		if err != nil {
			return err
		}
		tw := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
		fmt.Fprintln(tw, "IFACE\tCH\tIP\tMAC\tSTATE\tDETAIL")
		for _, st := range statuses {
			state := "HEALTHY"
			if !st.Healthy {
				state = "ISSUE"
			}
			fmt.Fprintf(tw, "%s\t%02d\t%s\t%s\t%s\t%s\n",
				st.Spec.Name, st.Spec.ChannelID, st.Spec.IP, st.Spec.MAC, state, st.Issue)
		}
		_ = tw.Flush()
		return nil
	case "systemd":
		fmt.Print(network.GenerateSystemdUnit(*binPath, *cfgPath, cfg.NeedsNetworkSetup()))
		return nil
	default:
		return fmt.Errorf("unknown net subcommand %q (expected setup, dvr-port, teardown, script, status, or systemd)", sub)
	}
}

func runValidate(args []string) error {
	fs := flag.NewFlagSet("validate", flag.ExitOnError)
	cfgPath := fs.String("config", "camerasplit.yaml", "Path to YAML configuration file")
	if err := fs.Parse(args); err != nil {
		return err
	}
	cfg, err := config.Load(*cfgPath)
	if err != nil {
		return err
	}
	enabled := 0
	for _, ch := range cfg.Channels {
		if ch.Enabled {
			enabled++
		}
	}
	fmt.Printf("Configuration valid: %s (%d total channels, %d enabled, mode=%s)\n",
		*cfgPath, len(cfg.Channels), enabled, cfg.Network.Mode)
	return nil
}
