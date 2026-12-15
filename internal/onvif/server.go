package onvif

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"sync/atomic"
	"time"
)

// SnapshotHandler serves JPEG snapshots for a camera's main or sub profile.
type SnapshotHandler func(ctx context.Context, isSub bool) ([]byte, string, error)

// Server is a single virtual ONVIF camera HTTP/SOAP server bound to one IP:Port.
type Server struct {
	Identity CameraIdentity
	Auth     AuthConfig
	Events   *EventBroker
	Snapshot SnapshotHandler
	Logger   *slog.Logger

	listenAddr string
	httpServer *http.Server
	listener   net.Listener

	requestsTotal atomic.Int64
	authFailures  atomic.Int64
	lastRequestAt atomic.Int64
}

// ServerStats exposes runtime telemetry for a virtual ONVIF camera server.
type ServerStats struct {
	ListenAddr        string    `json:"listen_addr"`
	AdvertiseURL      string    `json:"advertise_url"`
	RequestsTotal     int64     `json:"requests_total"`
	AuthFailures      int64     `json:"auth_failures"`
	LastRequestAt     time.Time `json:"last_request_at,omitempty"`
	Subscriptions     int       `json:"subscriptions"`
	MotionActive      bool      `json:"motion_active"`
	LastMotionAt      time.Time `json:"last_motion_at,omitempty"`
	MotionEventsTotal int64     `json:"motion_events_total"`
}

// NewServer constructs a virtual ONVIF camera HTTP/SOAP server.
func NewServer(listenAddr string, identity CameraIdentity, auth AuthConfig, snap SnapshotHandler, logger *slog.Logger) *Server {
	if logger == nil {
		logger = slog.Default()
	}
	s := &Server{
		Identity:   identity,
		Auth:       auth,
		Events:     NewEventBroker(identity.videoSourceCfgToken()),
		Snapshot:   snap,
		Logger:     logger.With("channel", identity.Channel.ID, "camera", identity.Channel.Name),
		listenAddr: listenAddr,
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/onvif/device_service", s.handleSOAP)
	mux.HandleFunc("/onvif/media_service", s.handleSOAP)
	mux.HandleFunc("/onvif/events_service", s.handleSOAP)
	mux.HandleFunc("/onvif/events_service/subscription/", s.handleSOAP)
	mux.HandleFunc("/snapshot/main", func(w http.ResponseWriter, r *http.Request) {
		s.handleSnapshot(w, r, false)
	})
	mux.HandleFunc("/snapshot/sub", func(w http.ResponseWriter, r *http.Request) {
		s.handleSnapshot(w, r, true)
	})
	// Some ONVIF clients POST directly to /onvif/services or /.
	mux.HandleFunc("/onvif/services", s.handleSOAP)
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			s.handleSOAP(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		_, _ = fmt.Fprintf(w, "CameraSplit Virtual ONVIF Camera — Channel %d (%s)\nMAC: %s\nUUID: %s\nONVIF: %s\n",
			s.Identity.Channel.ID, s.Identity.Channel.Name, s.Identity.Channel.MAC, s.Identity.Channel.UUID, s.Identity.deviceServiceURL())
	})

	s.httpServer = &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       90 * time.Second,
	}
	return s
}

// Start binds the TCP listener and begins serving ONVIF SOAP requests.
func (s *Server) Start() error {
	ln, err := net.Listen("tcp", s.listenAddr)
	if err != nil {
		return fmt.Errorf("listening on %s for channel %d: %w", s.listenAddr, s.Identity.Channel.ID, err)
	}
	s.listener = ln
	go func() {
		if err := s.httpServer.Serve(ln); err != nil && err != http.ErrServerClosed {
			s.Logger.Error("ONVIF HTTP server stopped unexpectedly", "error", err)
		}
	}()
	return nil
}

// Addr returns the actual bound network address (useful when binding to port 0 in tests).
func (s *Server) Addr() string {
	if s.listener != nil {
		return s.listener.Addr().String()
	}
	return s.listenAddr
}

// Stop gracefully shuts down the ONVIF HTTP server.
func (s *Server) Stop(ctx context.Context) error {
	if s.httpServer == nil {
		return nil
	}
	return s.httpServer.Shutdown(ctx)
}

// Stats returns live telemetry for this virtual ONVIF server.
func (s *Server) Stats() ServerStats {
	motionActive, lastMotion := s.Events.MotionActive()
	var lastReq time.Time
	if ts := s.lastRequestAt.Load(); ts > 0 {
		lastReq = time.Unix(0, ts).UTC()
	}
	return ServerStats{
		ListenAddr:        s.Addr(),
		AdvertiseURL:      s.Identity.deviceServiceURL(),
		RequestsTotal:     s.requestsTotal.Load(),
		AuthFailures:      s.authFailures.Load(),
		LastRequestAt:     lastReq,
		Subscriptions:     s.Events.SubscriptionCount(),
		MotionActive:      motionActive,
		LastMotionAt:      lastMotion,
		MotionEventsTotal: s.Events.EventsPublished(),
	}
}

func (s *Server) handleSnapshot(w http.ResponseWriter, r *http.Request, isSub bool) {
	if s.Snapshot == nil {
		http.Error(w, "snapshot handler unavailable", http.StatusServiceUnavailable)
		return
	}
	data, ct, err := s.Snapshot(r.Context(), isSub)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	if ct == "" {
		ct = "image/jpeg"
	}
	w.Header().Set("Content-Type", ct)
	w.Header().Set("Cache-Control", "no-cache")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
}

func (s *Server) handleSOAP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "ONVIF endpoint requires HTTP POST", http.StatusMethodNotAllowed)
		return
	}
	s.requestsTotal.Add(1)
	s.lastRequestAt.Store(time.Now().UnixNano())

	parsed, err := ParseSOAPRequest(io.LimitReader(r.Body, 512<<10))
	if err != nil {
		s.writeSOAP(w, http.StatusBadRequest, soapFault("Sender", "ter:WellFormed", "Malformed SOAP XML request"))
		return
	}

	action := parsed.Action
	if action == "" {
		s.writeSOAP(w, http.StatusBadRequest, soapFault("Sender", "ter:ActionNotSupported", "Missing SOAP body operation"))
		return
	}

	if !IsPublicAction(action) && !Authorize(r, parsed.Token, s.Auth) {
		s.authFailures.Add(1)
		w.Header().Set("WWW-Authenticate", fmt.Sprintf(`Basic realm="CameraSplit-CH%02d"`, s.Identity.Channel.ID))
		s.writeSOAP(w, http.StatusUnauthorized, soapFault("Sender", "ter:NotAuthorized", "The action requested requires authorization and the sender is not authorized"))
		return
	}

	// Extract subscription ID if path targets /onvif/events_service/subscription/<id>
	subID := ""
	const subPrefix = "/onvif/events_service/subscription/"
	if strings.HasPrefix(r.URL.Path, subPrefix) {
		subID = strings.TrimPrefix(r.URL.Path, subPrefix)
	}

	isMediaPath := strings.Contains(r.URL.Path, "media")
	isEventsPath := strings.Contains(r.URL.Path, "events")

	var respXML string
	status := http.StatusOK

	switch action {
	// --- Device Management Service (tds) ---
	case "GetSystemDateAndTime":
		respXML = renderGetSystemDateAndTime(time.Now())
	case "GetCapabilities":
		respXML = renderGetCapabilities(s.Identity, parsed.Category)
	case "GetServices":
		respXML = renderGetServices(s.Identity, parsed.IncludeCapability)
	case "GetServiceCapabilities":
		switch {
		case isMediaPath:
			respXML = renderGetMediaServiceCapabilities()
		case isEventsPath:
			respXML = renderGetEventServiceCapabilities()
		default:
			respXML = renderGetDeviceServiceCapabilities()
		}
	case "GetDeviceInformation":
		respXML = renderGetDeviceInformation(s.Identity)
	case "GetScopes":
		respXML = renderGetScopes(s.Identity)
	case "GetNetworkInterfaces":
		respXML = renderGetNetworkInterfaces(s.Identity)
	case "GetNetworkProtocols":
		respXML = renderGetNetworkProtocols(s.Identity)
	case "GetHostname":
		respXML = renderGetHostname(s.Identity)
	case "GetDNS":
		respXML = renderGetDNS()
	case "GetNTP":
		respXML = renderGetNTP()
	case "GetDiscoveryMode":
		respXML = renderGetDiscoveryMode()
	case "GetUsers":
		respXML = renderGetUsers(s.Identity.Username)
	case "GetWsdlUrl":
		respXML = wrapSOAP(fmt.Sprintf(`<tds:GetWsdlUrlResponse><tds:WsdlUrl>%s</tds:WsdlUrl></tds:GetWsdlUrlResponse>`, xmlEsc(s.Identity.deviceServiceURL())))

	// --- Media Service (trt) ---
	case "GetVideoSources":
		respXML = renderGetVideoSources(s.Identity)
	case "GetVideoSourceConfigurations":
		respXML = renderGetVideoSourceConfigurations(s.Identity)
	case "GetVideoSourceConfiguration":
		respXML = wrapSOAP(fmt.Sprintf(`<trt:GetVideoSourceConfigurationResponse><trt:Configuration token="%s">%s</trt:Configuration></trt:GetVideoSourceConfigurationResponse>`,
			xmlEsc(s.Identity.videoSourceCfgToken()), renderVideoSourceConfigInner(s.Identity)))
	case "GetProfiles":
		respXML = renderGetProfiles(s.Identity)
	case "GetProfile":
		respXML = renderGetProfile(s.Identity, parsed.ProfileToken)
	case "GetVideoEncoderConfigurations":
		respXML = renderGetVideoEncoderConfigurations(s.Identity)
	case "GetVideoEncoderConfiguration":
		respXML = renderGetVideoEncoderConfiguration(s.Identity, parsed.ConfigurationToken)
	case "GetVideoEncoderConfigurationOptions":
		tok := parsed.ProfileToken
		if tok == "" {
			tok = parsed.ConfigurationToken
		}
		respXML = renderGetVideoEncoderConfigurationOptions(s.Identity, tok)
	case "GetAudioSources":
		respXML = wrapSOAP(`<trt:GetAudioSourcesResponse/>`)
	case "GetAudioSourceConfigurations":
		respXML = wrapSOAP(`<trt:GetAudioSourceConfigurationsResponse/>`)
	case "GetAudioEncoderConfigurations":
		respXML = wrapSOAP(`<trt:GetAudioEncoderConfigurationsResponse/>`)
	case "GetStreamUri":
		respXML = renderGetStreamUri(s.Identity, parsed.ProfileToken)
	case "GetSnapshotUri":
		respXML = renderGetSnapshotUri(s.Identity, parsed.ProfileToken)
	case "GetGuaranteedNumberOfVideoEncoderInstances":
		respXML = wrapSOAP(`<trt:GetGuaranteedNumberOfVideoEncoderInstancesResponse><trt:TotalNumber>2</trt:TotalNumber><trt:H264>2</trt:H264></trt:GetGuaranteedNumberOfVideoEncoderInstancesResponse>`)
	case "SetSynchronizationPoint":
		if isEventsPath && subID != "" {
			s.Events.Sync(subID)
			respXML = wrapSOAP(`<tev:SetSynchronizationPointResponse/>`)
		} else {
			respXML = wrapSOAP(`<trt:SetSynchronizationPointResponse/>`)
		}

	// --- Events Service (tev / wsnt) ---
	case "GetEventProperties":
		respXML = renderGetEventProperties()
	case "CreatePullPointSubscription":
		ttl := ParseISO8601Duration(parsed.TerminationTime, 60*time.Second)
		id, now, term := s.Events.CreateSubscription(ttl)
		subURL := fmt.Sprintf("%s/subscription/%s", s.Identity.eventsServiceURL(), id)
		respXML = renderCreatePullPointSubscription(subURL, now, term)
	case "PullMessages":
		timeout := ParseISO8601Duration(parsed.Timeout, 5*time.Second)
		msgs, now, term, ok := s.Events.PullMessages(r.Context(), subID, timeout, parsed.MessageLimit)
		if !ok {
			status = http.StatusBadRequest
			respXML = soapFault("Sender", "ter:InvalidArgVal", "Unknown or expired PullPoint subscription")
		} else {
			respXML = renderPullMessages(s.Identity.videoSourceCfgToken(), msgs, now, term)
		}
	case "Renew":
		ttl := ParseISO8601Duration(parsed.TerminationTime, 60*time.Second)
		now, term, ok := s.Events.Renew(subID, ttl)
		if !ok {
			status = http.StatusBadRequest
			respXML = soapFault("Sender", "ter:InvalidArgVal", "Unknown or expired PullPoint subscription")
		} else {
			respXML = renderRenew(now, term)
		}
	case "Unsubscribe":
		s.Events.Unsubscribe(subID)
		respXML = wrapSOAP(`<wsnt:UnsubscribeResponse/>`)

	default:
		s.Logger.Debug("Unsupported ONVIF SOAP action requested", "action", action, "path", r.URL.Path)
		status = http.StatusBadRequest
		respXML = soapFault("Sender", "ter:ActionNotSupported", fmt.Sprintf("Action %s is not supported", action))
	}

	s.writeSOAP(w, status, respXML)
}

func (s *Server) writeSOAP(w http.ResponseWriter, status int, payload string) {
	w.Header().Set("Content-Type", "application/soap+xml; charset=utf-8")
	w.WriteHeader(status)
	_, _ = io.WriteString(w, payload)
}
