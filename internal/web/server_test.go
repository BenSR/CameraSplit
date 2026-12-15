package web

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"testing"

	"github.com/BenSR/CameraSplit/internal/config"
	"github.com/BenSR/CameraSplit/internal/manager"
)

func TestWebDashboardAndAPI(t *testing.T) {
	cfg := config.DefaultDS7216Config("127.0.0.1", "admin", "secretpw", 4)
	cfg.DVR.MotionEvents = false
	cfg.Network.WSDiscovery = false
	cfg.Network.AdvertiseIP = "127.0.0.1"
	for i := range cfg.Channels {
		cfg.Channels[i].ONVIFPort = 29001 + i
		cfg.Channels[i].RTSPPort = 29555 + i
	}

	mgr := manager.New(cfg, "", "test-v1", nil)
	if err := mgr.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer mgr.Stop(context.Background())

	srv := NewServer("127.0.0.1:0", mgr, context.Background(), nil)
	if err := srv.Start(); err != nil {
		t.Fatal(err)
	}
	defer srv.Stop(context.Background())

	base := "http://" + srv.Addr()

	// 1. Index HTML is embedded and served
	resp, err := http.Get(base + "/")
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("GET / failed: err=%v resp=%v", err, resp)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if len(body) < 500 {
		t.Fatalf("expected embedded HTML, got %d bytes", len(body))
	}

	// 2. /api/status returns 4 running cameras
	resp, err = http.Get(base + "/api/status")
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("GET /api/status failed: %v", err)
	}
	var st manager.SystemStatus
	_ = json.NewDecoder(resp.Body).Decode(&st)
	_ = resp.Body.Close()
	if st.RunningChannels != 4 {
		t.Fatalf("expected 4 running channels, got %d", st.RunningChannels)
	}

	// 3. /api/config redacts DVR password
	resp, err = http.Get(base + "/api/config")
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("GET /api/config failed: %v", err)
	}
	var gotCfg config.Config
	_ = json.NewDecoder(resp.Body).Decode(&gotCfg)
	_ = resp.Body.Close()
	if gotCfg.DVR.Password == "secretpw" {
		t.Fatalf("expected DVR password to be redacted in API response")
	}

	// 4. Snapshot preview returns JPEG
	resp, err = http.Get(base + "/api/channels/1/snapshot")
	if err != nil || resp.StatusCode != 200 || resp.Header.Get("Content-Type") != "image/jpeg" {
		t.Fatalf("snapshot preview unexpected: err=%v code=%d ct=%s", err, resp.StatusCode, resp.Header.Get("Content-Type"))
	}
	_ = resp.Body.Close()
}
