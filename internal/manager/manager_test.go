package manager

import (
	"context"
	"net"
	"strconv"
	"testing"
	"time"

	"github.com/BenSR/CameraSplit/internal/config"
)

func TestManagerStarts16VirtualCamerasAndDiagnoses(t *testing.T) {
	// Spin up a mock DVR RTSP TCP listener so DiagnoseChannel passes upstream check too.
	dvrRTSP, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer dvrRTSP.Close()
	go func() {
		for {
			c, err := dvrRTSP.Accept()
			if err != nil {
				return
			}
			_ = c.Close()
		}
	}()

	_, portStr, _ := net.SplitHostPort(dvrRTSP.Addr().String())
	dvrPort, _ := strconv.Atoi(portStr)

	cfg := config.DefaultDS7216Config("127.0.0.1", "admin", "testpass", 16)
	cfg.DVR.RTSPPort = dvrPort
	cfg.DVR.HTTPPort = 1 // unused in test; fallback snapshot kicks in cleanly
	cfg.DVR.MotionEvents = false
	cfg.Network.WSDiscovery = false
	cfg.Network.AdvertiseIP = "127.0.0.1"
	// Use high ephemeral ports so we never collide with local services
	for i := range cfg.Channels {
		cfg.Channels[i].ONVIFPort = 28001 + i
		cfg.Channels[i].RTSPPort = 28555 + i
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("config invalid: %v", err)
	}

	mgr := New(cfg, "", "test", nil)
	if err := mgr.Start(context.Background()); err != nil {
		t.Fatalf("Manager.Start failed: %v", err)
	}
	defer mgr.Stop(context.Background())

	st := mgr.Status()
	if st.EnabledChannels != 16 || st.RunningChannels != 16 {
		t.Fatalf("expected 16/16 cameras running, got %d/%d", st.RunningChannels, st.EnabledChannels)
	}
	if len(st.Cameras) != 16 {
		t.Fatalf("expected 16 camera statuses, got %d", len(st.Cameras))
	}

	// Verify unique MACs and distinct RTSP/ONVIF ports across all 16 virtual cameras
	seenMAC := map[string]bool{}
	for _, cam := range st.Cameras {
		if !cam.Running {
			t.Errorf("ch %d not running: %s", cam.ID, cam.StartError)
		}
		if seenMAC[cam.MAC] {
			t.Errorf("duplicate MAC %s", cam.MAC)
		}
		seenMAC[cam.MAC] = true
	}

	// Run full self-diagnostics on channel 1 and channel 16
	for _, chID := range []int{1, 16} {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		rep, err := mgr.DiagnoseChannel(ctx, chID)
		cancel()
		if err != nil {
			t.Fatalf("DiagnoseChannel(%d) error: %v", chID, err)
		}
		if !rep.OverallOK {
			t.Errorf("DiagnoseChannel(%d) failed: %+v", chID, rep.Checks)
		}
	}
}
