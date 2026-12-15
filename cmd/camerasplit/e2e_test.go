package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/md5"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/BenSR/CameraSplit/internal/config"
	"github.com/BenSR/CameraSplit/internal/hikvision"
	"github.com/BenSR/CameraSplit/internal/manager"
	"github.com/BenSR/CameraSplit/internal/onvif"
	"github.com/BenSR/CameraSplit/internal/web"
)

// TestEndToEnd16ChannelDS7216ToUniFiProtect simulates a complete Hikvision DS-7216HUHI-K2
// 16-channel DVR (ISAPI Digest HTTP + 16-channel RTSP + live ISAPI alertStream motion)
// connected through CameraSplit into a simulated UniFi Protect client adopting all 16 channels.
func TestEndToEnd16ChannelDS7216ToUniFiProtect(t *testing.T) {
	const (
		dvrUser = "admin"
		dvrPass = "DS7216Secret!"
		realm   = "DS-7216HUHI-K2"
		nonce   = "abcde0123456789fedcba"
	)

	// 1. Build a tiny valid JPEG snapshot served by the simulated DVR
	var jpegBuf bytes.Buffer
	img := image.NewRGBA(image.Rect(0, 0, 64, 36))
	for y := 0; y < 36; y++ {
		for x := 0; x < 64; x++ {
			img.SetRGBA(x, y, color.RGBA{R: 10, G: 120, B: 200, A: 255})
		}
	}
	_ = jpeg.Encode(&jpegBuf, img, nil)
	sampleJPEG := jpegBuf.Bytes()

	// 2. Mock Hikvision DS-7216HUHI-K2 ISAPI HTTP server with Digest auth + 16 channels + alertStream
	motionTrigger := make(chan int, 4)
	isapiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth := r.Header.Get("Authorization")
		if !strings.HasPrefix(auth, "Digest ") {
			w.Header().Set("WWW-Authenticate", fmt.Sprintf(`Digest realm="%s", nonce="%s", qop="auth", algorithm=MD5`, realm, nonce))
			http.Error(w, "Unauthorized", http.StatusUnauthorized)
			return
		}
		// Verify Digest response
		params := map[string]string{}
		for _, part := range strings.Split(strings.TrimPrefix(auth, "Digest "), ",") {
			kv := strings.SplitN(strings.TrimSpace(part), "=", 2)
			if len(kv) == 2 {
				params[strings.ToLower(strings.TrimSpace(kv[0]))] = strings.Trim(strings.TrimSpace(kv[1]), `"`)
			}
		}
		md5Hex := func(s string) string {
			sum := md5.Sum([]byte(s))
			return hex.EncodeToString(sum[:])
		}
		ha1 := md5Hex(dvrUser + ":" + realm + ":" + dvrPass)
		ha2 := md5Hex(r.Method + ":" + params["uri"])
		wantResp := md5Hex(fmt.Sprintf("%s:%s:%s:%s:%s:%s", ha1, nonce, params["nc"], params["cnonce"], params["qop"], ha2))
		if params["response"] != wantResp {
			http.Error(w, "Bad digest", http.StatusUnauthorized)
			return
		}

		switch {
		case r.URL.Path == "/ISAPI/System/deviceInfo":
			w.Header().Set("Content-Type", "application/xml")
			_, _ = w.Write([]byte(`<DeviceInfo><deviceName>Main DVR</deviceName><model>DS-7216HUHI-K2</model><serialNumber>DS7216-999</serialNumber><firmwareVersion>V4.30.210</firmwareVersion></DeviceInfo>`))

		case r.URL.Path == "/ISAPI/System/Video/inputs/channels":
			var sb strings.Builder
			sb.WriteString(`<VideoInputChannelList>`)
			for ch := 1; ch <= 16; ch++ {
				sb.WriteString(fmt.Sprintf(`<VideoInputChannel><id>%d</id><name>BNC Cam %02d</name><videoFormat>PAL</videoFormat><resDesc>1080P@25</resDesc></VideoInputChannel>`, ch, ch))
			}
			sb.WriteString(`</VideoInputChannelList>`)
			w.Header().Set("Content-Type", "application/xml")
			_, _ = w.Write([]byte(sb.String()))

		case r.URL.Path == "/ISAPI/Streaming/channels":
			var sb strings.Builder
			sb.WriteString(`<StreamingChannelList>`)
			for ch := 1; ch <= 16; ch++ {
				sb.WriteString(fmt.Sprintf(
					`<StreamingChannel><id>%d01</id><enabled>true</enabled><Video><videoCodecType>H.264</videoCodecType><videoResolutionWidth>1920</videoResolutionWidth><videoResolutionHeight>1080</videoResolutionHeight><vbrUpperCap>4096</vbrUpperCap><maxFrameRate>2500</maxFrameRate></Video></StreamingChannel>`, ch))
				sb.WriteString(fmt.Sprintf(
					`<StreamingChannel><id>%d02</id><enabled>true</enabled><Video><videoCodecType>H.264</videoCodecType><videoResolutionWidth>704</videoResolutionWidth><videoResolutionHeight>576</videoResolutionHeight><vbrUpperCap>512</vbrUpperCap><maxFrameRate>1500</maxFrameRate></Video></StreamingChannel>`, ch))
			}
			sb.WriteString(`</StreamingChannelList>`)
			w.Header().Set("Content-Type", "application/xml")
			_, _ = w.Write([]byte(sb.String()))

		case strings.HasPrefix(r.URL.Path, "/ISAPI/Streaming/channels/") && strings.HasSuffix(r.URL.Path, "/picture"):
			w.Header().Set("Content-Type", "image/jpeg")
			_, _ = w.Write(sampleJPEG)

		case r.URL.Path == "/ISAPI/Event/notification/alertStream":
			flusher, _ := w.(http.Flusher)
			w.Header().Set("Content-Type", "multipart/mixed; boundary=boundary")
			w.WriteHeader(http.StatusOK)
			if flusher != nil {
				flusher.Flush()
			}
			for {
				select {
				case <-r.Context().Done():
					return
				case chID := <-motionTrigger:
					_, _ = fmt.Fprintf(w, "--boundary\r\nContent-Type: application/xml\r\n\r\n<EventNotificationAlert><channelID>%d</channelID><eventType>VMD</eventType><eventState>active</eventState></EventNotificationAlert>\r\n", chID)
					if flusher != nil {
						flusher.Flush()
					}
				}
			}

		default:
			http.NotFound(w, r)
		}
	}))
	defer isapiSrv.Close()

	// 3. Mock Hikvision DS-7216HUHI-K2 RTSP server accepting concurrent streams on all 16 channels
	rtspLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer rtspLn.Close()
	go func() {
		for {
			c, err := rtspLn.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				br := bufio.NewReader(conn)
				reqLine, err := br.ReadString('\n')
				if err != nil {
					return
				}
				for {
					l, err := br.ReadString('\n')
					if err != nil || strings.TrimSpace(l) == "" {
						break
					}
				}
				_, _ = fmt.Fprintf(conn, "RTSP/1.0 200 OK\r\nCSeq: 1\r\nX-Matched-URI: %s\r\n\r\n", strings.TrimSpace(reqLine))
			}(c)
		}
	}()

	isapiURL, _ := url.Parse(isapiSrv.URL)
	dvrHTTPPort, _ := strconv.Atoi(isapiURL.Port())
	_, rtspPortStr, _ := net.SplitHostPort(rtspLn.Addr().String())
	dvrRTSPPort, _ := strconv.Atoi(rtspPortStr)

	// 4. Discover all 16 channels from simulated DS-7216HUHI-K2 via ISAPI
	dvrClient := hikvision.NewClient("127.0.0.1", dvrHTTPPort, dvrRTSPPort, dvrUser, dvrPass, 5*time.Second)
	disc, err := dvrClient.Discover(context.Background())
	if err != nil {
		t.Fatalf("ISAPI Discover failed: %v", err)
	}
	if len(disc.Channels) != 16 {
		t.Fatalf("expected 16 discovered channels, got %d", len(disc.Channels))
	}

	// 5. Build CameraSplit config & apply discovery
	cfg := config.DefaultDS7216Config("127.0.0.1", dvrUser, dvrPass, 16)
	cfg.DVR.HTTPPort = dvrHTTPPort
	cfg.DVR.RTSPPort = dvrRTSPPort
	cfg.DVR.MotionEvents = true
	cfg.Network.WSDiscovery = false // avoid binding host UDP 3702 in parallel test runs
	cfg.Network.AdvertiseIP = "127.0.0.1"
	for i := range cfg.Channels {
		cfg.Channels[i].ONVIFPort = 31001 + i
		cfg.Channels[i].RTSPPort = 31555 + i
	}
	hikvision.ApplyDiscovery(cfg, disc)
	if err := cfg.Validate(); err != nil {
		t.Fatalf("config invalid after ApplyDiscovery: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	mgr := manager.New(cfg, "", "e2e", nil)
	if err := mgr.Start(ctx); err != nil {
		t.Fatalf("Manager.Start failed: %v", err)
	}
	defer mgr.Stop(context.Background())

	webSrv := web.NewServer("127.0.0.1:0", mgr, ctx, nil)
	if err := webSrv.Start(); err != nil {
		t.Fatalf("Web server start failed: %v", err)
	}
	defer webSrv.Stop(context.Background())

	// 6. Simulate UniFi Protect adopting ALL 16 virtual ONVIF cameras concurrently!
	created := time.Now().UTC().Format("2006-01-02T15:04:05Z")
	nonceB64, digestB64 := onvif.ComputeWSSEDigest([]byte("unifi-protect-e2e"), created, dvrPass)
	wsseHdr := fmt.Sprintf(`<s:Header><wsse:Security xmlns:wsse="http://docs.oasis-open.org/wss/2004/01/oasis-200401-wss-wssecurity-secext-1.0.xsd" xmlns:wsu="http://docs.oasis-open.org/wss/2004/01/oasis-200401-wss-wssecurity-utility-1.0.xsd"><wsse:UsernameToken><wsse:Username>%s</wsse:Username><wsse:Password Type="http://docs.oasis-open.org/wss/2004/01/oasis-200401-wss-username-token-profile-1.0#PasswordDigest">%s</wsse:Password><wsse:Nonce>%s</wsse:Nonce><wsu:Created>%s</wsu:Created></wsse:UsernameToken></wsse:Security></s:Header>`,
		dvrUser, digestB64, nonceB64, created)

	var mu sync.Mutex
	seenMACs := make(map[string]int)
	var wg sync.WaitGroup

	for _, ch := range cfg.Channels {
		wg.Add(1)
		go func(ch config.ChannelConfig) {
			defer wg.Done()
			onvifBase := fmt.Sprintf("http://127.0.0.1:%d", ch.ONVIFPort)

			// A) Verify GetNetworkInterfaces returns unique MAC
			resp, err := http.Post(onvifBase+"/onvif/device_service", "application/soap+xml",
				strings.NewReader(`<s:Envelope xmlns:s="http://www.w3.org/2003/05/soap-envelope">`+wsseHdr+`<s:Body><tds:GetNetworkInterfaces xmlns:tds="http://www.onvif.org/ver10/device/wsdl"/></s:Body></s:Envelope>`))
			if err != nil {
				t.Errorf("ch %d GetNetworkInterfaces err: %v", ch.ID, err)
				return
			}
			bodyBytes, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			body := string(bodyBytes)
			if resp.StatusCode != 200 || !strings.Contains(strings.ToLower(body), strings.ToLower(ch.MAC)) {
				t.Errorf("ch %d GetNetworkInterfaces bad response (%d): %s", ch.ID, resp.StatusCode, body)
				return
			}
			mu.Lock()
			if prev, dup := seenMACs[ch.MAC]; dup {
				t.Errorf("duplicate MAC %s between ch %d and ch %d", ch.MAC, prev, ch.ID)
			}
			seenMACs[ch.MAC] = ch.ID
			mu.Unlock()

			// B) Verify GetStreamUri returns exact Hikvision channel path /Streaming/Channels/<ch>01
			resp, err = http.Post(onvifBase+"/onvif/media_service", "application/soap+xml",
				strings.NewReader(`<s:Envelope xmlns:s="http://www.w3.org/2003/05/soap-envelope">`+wsseHdr+`<s:Body><trt:GetStreamUri xmlns:trt="http://www.onvif.org/ver10/media/wsdl"><trt:ProfileToken>Profile_Main</trt:ProfileToken></trt:GetStreamUri></s:Body></s:Envelope>`))
			if err != nil {
				t.Errorf("ch %d GetStreamUri err: %v", ch.ID, err)
				return
			}
			bodyBytes, _ = io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			wantPath := fmt.Sprintf("/Streaming/Channels/%d01", ch.ID)
			if !strings.Contains(string(bodyBytes), wantPath) {
				t.Errorf("ch %d GetStreamUri missing %s: %s", ch.ID, wantPath, string(bodyBytes))
				return
			}

			// C) Open RTSP stream through the virtual camera's RTSP proxy and confirm DVR responds
			rtspConn, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", ch.RTSPPort), 3*time.Second)
			if err != nil {
				t.Errorf("ch %d RTSP dial err: %v", ch.ID, err)
				return
			}
			defer rtspConn.Close()
			_, _ = fmt.Fprintf(rtspConn, "DESCRIBE rtsp://127.0.0.1:%d%s RTSP/1.0\r\nCSeq: 1\r\n\r\n", ch.RTSPPort, wantPath)
			line, err := bufio.NewReader(rtspConn).ReadString('\n')
			if err != nil || !strings.HasPrefix(line, "RTSP/1.0 200 OK") {
				t.Errorf("ch %d RTSP response unexpected: %q (err=%v)", ch.ID, line, err)
			}

			// D) Verify live JPEG snapshot from DVR through ONVIF snapshot endpoint
			sResp, err := http.Get(onvifBase + "/snapshot/main")
			if err != nil || sResp.StatusCode != 200 {
				t.Errorf("ch %d snapshot failed: err=%v resp=%v", ch.ID, err, sResp)
				return
			}
			sData, _ := io.ReadAll(sResp.Body)
			_ = sResp.Body.Close()
			if !bytes.Equal(sData, sampleJPEG) {
				t.Errorf("ch %d snapshot did not match live DVR JPEG (got %d bytes)", ch.ID, len(sData))
			}
		}(ch)
	}
	wg.Wait()

	if len(seenMACs) != 16 {
		t.Fatalf("expected 16 distinct ONVIF MACs adopted, got %d", len(seenMACs))
	}

	// 7. Verify shared Hikvision ISAPI alertStream bridges motion directly into Channel 12's ONVIF PullPoint!
	ch12Base := fmt.Sprintf("http://127.0.0.1:%d", cfg.Channels[11].ONVIFPort)
	subResp, err := http.Post(ch12Base+"/onvif/events_service", "application/soap+xml",
		strings.NewReader(`<s:Envelope xmlns:s="http://www.w3.org/2003/05/soap-envelope">`+wsseHdr+`<s:Body><tev:CreatePullPointSubscription xmlns:tev="http://www.onvif.org/ver10/events/wsdl"><tev:InitialTerminationTime>PT60S</tev:InitialTerminationTime></tev:CreatePullPointSubscription></s:Body></s:Envelope>`))
	if err != nil || subResp.StatusCode != 200 {
		t.Fatalf("ch12 PullPoint subscribe failed: err=%v resp=%v", err, subResp)
	}
	_ = subResp.Body.Close()

	// Wait briefly for alertStream connection, then emit motion on channel 12
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if mgr.Status().AlertConnected {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	motionTrigger <- 12

	// Pull initial + active motion event from ch12
	time.Sleep(100 * time.Millisecond)
	pullResp, err := http.Post(ch12Base+"/onvif/events_service/subscription/sub-1", "application/soap+xml",
		strings.NewReader(`<s:Envelope xmlns:s="http://www.w3.org/2003/05/soap-envelope">`+wsseHdr+`<s:Body><tev:PullMessages xmlns:tev="http://www.onvif.org/ver10/events/wsdl"><tev:Timeout>PT2S</tev:Timeout><tev:MessageLimit>10</tev:MessageLimit></tev:PullMessages></s:Body></s:Envelope>`))
	if err != nil {
		t.Fatalf("PullMessages failed: %v", err)
	}
	pullBody, _ := io.ReadAll(pullResp.Body)
	_ = pullResp.Body.Close()
	if !strings.Contains(string(pullBody), `Value="true"`) {
		t.Fatalf("expected ch12 ONVIF PullMessages to contain IsMotion=true from DVR alertStream, got: %s", string(pullBody))
	}

	// 8. Verify Web UI /api/status reports all 16 running cameras with discovered names
	apiResp, err := http.Get("http://" + webSrv.Addr() + "/api/status")
	if err != nil {
		t.Fatalf("GET /api/status failed: %v", err)
	}
	var sysStatus manager.SystemStatus
	_ = json.NewDecoder(apiResp.Body).Decode(&sysStatus)
	_ = apiResp.Body.Close()

	if sysStatus.RunningChannels != 16 {
		t.Fatalf("expected 16 running channels in web API, got %d", sysStatus.RunningChannels)
	}
	if sysStatus.Cameras[15].Name != "BNC Cam 16" {
		t.Fatalf("expected ch16 name 'BNC Cam 16', got %q", sysStatus.Cameras[15].Name)
	}
}
