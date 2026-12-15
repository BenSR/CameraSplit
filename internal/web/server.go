package web

import (
	"context"
	"embed"
	"encoding/json"
	"fmt"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/BenSR/CameraSplit/internal/config"
	"github.com/BenSR/CameraSplit/internal/hikvision"
	"github.com/BenSR/CameraSplit/internal/manager"
	"github.com/BenSR/CameraSplit/internal/network"
)

//go:embed static/*
var staticFS embed.FS

// Server serves the embedded Web Dashboard and JSON management API.
type Server struct {
	listenAddr string
	mgr        *manager.Manager
	parentCtx  context.Context
	logger     *slog.Logger
	httpServer *http.Server
	listener   net.Listener
}

// NewServer creates the embedded Web UI & REST API server.
func NewServer(listenAddr string, mgr *manager.Manager, parentCtx context.Context, logger *slog.Logger) *Server {
	if logger == nil {
		logger = slog.Default()
	}
	s := &Server{
		listenAddr: listenAddr,
		mgr:        mgr,
		parentCtx:  parentCtx,
		logger:     logger.With("component", "web-ui"),
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/api/status", s.handleStatus)
	mux.HandleFunc("/api/config", s.handleConfig)
	mux.HandleFunc("/api/discover", s.handleDiscover)
	mux.HandleFunc("/api/discover/apply", s.handleDiscoverApply)
	mux.HandleFunc("/api/channels/", s.handleChannelActions)
	mux.HandleFunc("/api/network/interfaces", s.handleHostInterfaces)
	mux.HandleFunc("/api/network/status", s.handleMacVLANStatus)
	mux.HandleFunc("/api/network/macvlan-script", s.handleMacVLANScript)
	mux.HandleFunc("/api/network/systemd-unit", s.handleSystemdUnit)

	sub, _ := fs.Sub(staticFS, "static")
	fileServer := http.FileServer(http.FS(sub))
	mux.Handle("/", fileServer)

	s.httpServer = &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       60 * time.Second,
	}
	return s
}

// Start begins serving the Web Dashboard.
func (s *Server) Start() error {
	ln, err := net.Listen("tcp", s.listenAddr)
	if err != nil {
		return fmt.Errorf("web UI listen %s: %w", s.listenAddr, err)
	}
	s.listener = ln
	s.logger.Info("Web dashboard listening", "addr", ln.Addr().String())
	go func() {
		if err := s.httpServer.Serve(ln); err != nil && err != http.ErrServerClosed {
			s.logger.Error("Web dashboard server exited", "error", err)
		}
	}()
	return nil
}

// Addr returns the bound listener address.
func (s *Server) Addr() string {
	if s.listener != nil {
		return s.listener.Addr().String()
	}
	return s.listenAddr
}

// Stop gracefully shuts down the Web Dashboard.
func (s *Server) Stop(ctx context.Context) error {
	if s.httpServer == nil {
		return nil
	}
	return s.httpServer.Shutdown(ctx)
}

func (s *Server) handleStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSONError(w, http.StatusMethodNotAllowed, "GET required")
		return
	}
	writeJSON(w, http.StatusOK, s.mgr.Status())
}

func (s *Server) handleConfig(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		writeJSON(w, http.StatusOK, s.mgr.ConfigCopy(true))
	case http.MethodPut, http.MethodPost:
		var newCfg config.Config
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 2<<20)).Decode(&newCfg); err != nil {
			writeJSONError(w, http.StatusBadRequest, "invalid JSON config: "+err.Error())
			return
		}
		if err := s.mgr.UpdateConfig(s.parentCtx, &newCfg, true); err != nil {
			writeJSONError(w, http.StatusBadRequest, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":     true,
			"status": s.mgr.Status(),
		})
	default:
		writeJSONError(w, http.StatusMethodNotAllowed, "GET or PUT required")
	}
}

type discoverRequest struct {
	Host     string `json:"host"`
	HTTPPort int    `json:"http_port"`
	RTSPPort int    `json:"rtsp_port"`
	Username string `json:"username"`
	Password string `json:"password"`
}

func (s *Server) handleDiscover(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSONError(w, http.StatusMethodNotAllowed, "POST required")
		return
	}
	var req discoverRequest
	_ = json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&req)

	ctx, cancel := context.WithTimeout(r.Context(), 12*time.Second)
	defer cancel()
	res, err := s.mgr.DiscoverDVR(ctx, req.Host, req.HTTPPort, req.RTSPPort, req.Username, req.Password)
	if err != nil {
		writeJSONError(w, http.StatusBadGateway, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, res)
}

type discoverApplyRequest struct {
	DVR       discoverRequest           `json:"dvr"`
	Discovery hikvision.DiscoveryResult `json:"discovery"`
}

func (s *Server) handleDiscoverApply(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSONError(w, http.StatusMethodNotAllowed, "POST required")
		return
	}
	var req discoverApplyRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 2<<20)).Decode(&req); err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}

	cfg := s.mgr.ConfigCopy(false)
	if req.DVR.Host != "" {
		cfg.DVR.Host = req.DVR.Host
	}
	if req.DVR.HTTPPort > 0 {
		cfg.DVR.HTTPPort = req.DVR.HTTPPort
	}
	if req.DVR.RTSPPort > 0 {
		cfg.DVR.RTSPPort = req.DVR.RTSPPort
	}
	if req.DVR.Username != "" {
		cfg.DVR.Username = req.DVR.Username
	}
	if req.DVR.Password != "" && req.DVR.Password != "••••••••" {
		cfg.DVR.Password = req.DVR.Password
	}

	hikvision.ApplyDiscovery(&cfg, &req.Discovery)
	if err := s.mgr.UpdateConfig(s.parentCtx, &cfg, true); err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":     true,
		"status": s.mgr.Status(),
	})
}

func (s *Server) handleChannelActions(w http.ResponseWriter, r *http.Request) {
	// Routes:
	// GET  /api/channels/{id}/snapshot
	// POST /api/channels/{id}/diagnose
	// POST /api/channels/{id}/test-motion
	rest := strings.TrimPrefix(r.URL.Path, "/api/channels/")
	parts := strings.Split(rest, "/")
	if len(parts) != 2 {
		writeJSONError(w, http.StatusNotFound, "invalid channel endpoint")
		return
	}
	chID, err := strconv.Atoi(parts[0])
	if err != nil || chID <= 0 {
		writeJSONError(w, http.StatusBadRequest, "invalid channel id")
		return
	}

	switch parts[1] {
	case "snapshot":
		isSub := r.URL.Query().Get("stream") == "sub"
		data, ct, err := s.mgr.FetchChannelSnapshot(r.Context(), chID, isSub)
		if err != nil {
			writeJSONError(w, http.StatusNotFound, err.Error())
			return
		}
		w.Header().Set("Content-Type", ct)
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(data)

	case "diagnose":
		if r.Method != http.MethodPost {
			writeJSONError(w, http.StatusMethodNotAllowed, "POST required")
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
		defer cancel()
		rep, err := s.mgr.DiagnoseChannel(ctx, chID)
		if err != nil {
			writeJSONError(w, http.StatusNotFound, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, rep)

	case "test-motion":
		if r.Method != http.MethodPost {
			writeJSONError(w, http.StatusMethodNotAllowed, "POST required")
			return
		}
		if err := s.mgr.TriggerTestMotion(chID); err != nil {
			writeJSONError(w, http.StatusBadRequest, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "channel": chID})

	default:
		writeJSONError(w, http.StatusNotFound, "unknown channel action")
	}
}

func (s *Server) handleHostInterfaces(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"default_interface": network.DetectDefaultInterface(),
		"primary_ip":        config.DetectPrimaryIP(),
		"interfaces":        network.ListHostInterfaces(),
	})
}

func (s *Server) handleMacVLANStatus(w http.ResponseWriter, r *http.Request) {
	cfg := s.mgr.ConfigCopy(false)
	if cfg.Network.Mode != config.NetworkModeMacVLAN {
		writeJSON(w, http.StatusOK, map[string]any{
			"mode":       cfg.Network.Mode,
			"interfaces": []any{},
		})
		return
	}
	statuses, err := network.CheckStatus(&cfg)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"mode":       cfg.Network.Mode,
		"interfaces": statuses,
	})
}

func (s *Server) handleMacVLANScript(w http.ResponseWriter, r *http.Request) {
	cfg := s.mgr.ConfigCopy(false)
	// Allow previewing script even if user hasn't switched mode yet by projecting defaults
	if cfg.Network.Mode != config.NetworkModeMacVLAN {
		cfg.Network.Mode = config.NetworkModeMacVLAN
		if cfg.Network.MacVLAN.IPStart == "" {
			cfg.Network.MacVLAN.IPStart = "192.168.1.201"
		}
		for i := range cfg.Channels {
			cfg.Channels[i].BindIP = ""
		}
		cfg.ApplyDefaults()
	}
	script, err := network.GenerateSetupScript(&cfg)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	teardown := network.GenerateTeardownScript(&cfg)
	writeJSON(w, http.StatusOK, map[string]string{
		"setup_script":    script,
		"teardown_script": teardown,
	})
}

func (s *Server) handleSystemdUnit(w http.ResponseWriter, r *http.Request) {
	cfg := s.mgr.ConfigCopy(false)
	unit := network.GenerateSystemdUnit("/usr/local/bin/camerasplit", "/etc/camerasplit/camerasplit.yaml", cfg.Network.Mode == config.NetworkModeMacVLAN)
	writeJSON(w, http.StatusOK, map[string]string{
		"unit": unit,
	})
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func writeJSONError(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, map[string]any{"error": msg})
}
