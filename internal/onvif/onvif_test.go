package onvif

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/BenSR/CameraSplit/internal/config"
)

func soapPost(t *testing.T, url, body string) (int, string) {
	t.Helper()
	resp, err := http.Post(url, "application/soap+xml; charset=utf-8", strings.NewReader(body))
	if err != nil {
		t.Fatalf("POST %s failed: %v", url, err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(raw)
}

func makeWSSEHeader(user, pass string) string {
	created := time.Now().UTC().Format("2006-01-02T15:04:05Z")
	nonceB64, digestB64 := ComputeWSSEDigest([]byte("test-nonce-12345"), created, pass)
	return fmt.Sprintf(`<s:Header><wsse:Security xmlns:wsse="http://docs.oasis-open.org/wss/2004/01/oasis-200401-wss-wssecurity-secext-1.0.xsd" xmlns:wsu="http://docs.oasis-open.org/wss/2004/01/oasis-200401-wss-wssecurity-utility-1.0.xsd"><wsse:UsernameToken><wsse:Username>%s</wsse:Username><wsse:Password Type="http://docs.oasis-open.org/wss/2004/01/oasis-200401-wss-username-token-profile-1.0#PasswordDigest">%s</wsse:Password><wsse:Nonce>%s</wsse:Nonce><wsu:Created>%s</wsu:Created></wsse:UsernameToken></wsse:Security></s:Header>`,
		user, digestB64, nonceB64, created)
}

func TestONVIFServerUniFiProtectFlow(t *testing.T) {
	ch := config.DefaultHikvisionChannel(5, config.NetworkModeMultiPort)
	ch.Name = "Side Alley"
	id := CameraIdentity{
		Channel:         ch,
		AdvertiseIP:     "192.168.1.50",
		Manufacturer:    "Hikvision",
		Model:           "DS-7216HUHI-K2",
		FirmwareVersion: "V4.30.210",
		SerialNumber:    "DS7216-CH05",
		HardwareID:      "DS-7216HUHI-K2",
		Username:        "admin",
		RTSPMode:        config.RTSPModePassthrough,
		EventsEnabled:   true,
	}
	auth := AuthConfig{
		Mode:             config.AuthModeValidate,
		Username:         "admin",
		Password:         "UnifiPass!",
		ClockSkewSeconds: 300,
	}

	snapHandler := func(ctx context.Context, isSub bool) ([]byte, string, error) {
		return []byte{0xFF, 0xD8, 0xFF, 0xD9}, "image/jpeg", nil
	}

	srv := NewServer("127.0.0.1:0", id, auth, snapHandler, nil)
	if err := srv.Start(); err != nil {
		t.Fatalf("Start failed: %v", err)
	}
	defer srv.Stop(context.Background())

	base := "http://" + srv.Addr()

	// 1. Public call (GetSystemDateAndTime) succeeds without auth
	code, body := soapPost(t, base+"/onvif/device_service",
		`<s:Envelope xmlns:s="http://www.w3.org/2003/05/soap-envelope"><s:Body><tds:GetSystemDateAndTime xmlns:tds="http://www.onvif.org/ver10/device/wsdl"/></s:Body></s:Envelope>`)
	if code != 200 || !strings.Contains(body, "GetSystemDateAndTimeResponse") {
		t.Fatalf("GetSystemDateAndTime failed: %d %s", code, body)
	}

	// 2. Authenticated call without credentials must fail with 401 NotAuthorized
	code, body = soapPost(t, base+"/onvif/device_service",
		`<s:Envelope xmlns:s="http://www.w3.org/2003/05/soap-envelope"><s:Body><tds:GetDeviceInformation xmlns:tds="http://www.onvif.org/ver10/device/wsdl"/></s:Body></s:Envelope>`)
	if code != 401 || !strings.Contains(body, "ter:NotAuthorized") {
		t.Fatalf("expected 401 NotAuthorized, got: %d %s", code, body)
	}

	hdr := makeWSSEHeader("admin", "UnifiPass!")

	// 3. GetNetworkInterfaces returns this channel's unique MAC address
	code, body = soapPost(t, base+"/onvif/device_service",
		`<s:Envelope xmlns:s="http://www.w3.org/2003/05/soap-envelope">`+hdr+`<s:Body><tds:GetNetworkInterfaces xmlns:tds="http://www.onvif.org/ver10/device/wsdl"/></s:Body></s:Envelope>`)
	if code != 200 || !strings.Contains(strings.ToLower(body), strings.ToLower(ch.MAC)) {
		t.Fatalf("GetNetworkInterfaces missing MAC %s: %d %s", ch.MAC, code, body)
	}

	// 4. GetProfiles returns both Profile_Main and Profile_Sub
	code, body = soapPost(t, base+"/onvif/media_service",
		`<s:Envelope xmlns:s="http://www.w3.org/2003/05/soap-envelope">`+hdr+`<s:Body><trt:GetProfiles xmlns:trt="http://www.onvif.org/ver10/media/wsdl"/></s:Body></s:Envelope>`)
	if code != 200 || !strings.Contains(body, ProfileMainToken) || !strings.Contains(body, ProfileSubToken) {
		t.Fatalf("GetProfiles missing profiles: %d %s", code, body)
	}

	// 5. GetStreamUri for main & sub returns channel 5 paths (501 & 502)
	code, body = soapPost(t, base+"/onvif/media_service",
		`<s:Envelope xmlns:s="http://www.w3.org/2003/05/soap-envelope">`+hdr+`<s:Body><trt:GetStreamUri xmlns:trt="http://www.onvif.org/ver10/media/wsdl"><trt:ProfileToken>Profile_Main</trt:ProfileToken></trt:GetStreamUri></s:Body></s:Envelope>`)
	if code != 200 || !strings.Contains(body, "/Streaming/Channels/501") {
		t.Fatalf("GetStreamUri main unexpected: %d %s", code, body)
	}

	code, body = soapPost(t, base+"/onvif/media_service",
		`<s:Envelope xmlns:s="http://www.w3.org/2003/05/soap-envelope">`+hdr+`<s:Body><trt:GetStreamUri xmlns:trt="http://www.onvif.org/ver10/media/wsdl"><trt:ProfileToken>Profile_Sub</trt:ProfileToken></trt:GetStreamUri></s:Body></s:Envelope>`)
	if code != 200 || !strings.Contains(body, "/Streaming/Channels/502") {
		t.Fatalf("GetStreamUri sub unexpected: %d %s", code, body)
	}

	// 6. Events PullPoint subscription + motion push
	code, body = soapPost(t, base+"/onvif/events_service",
		`<s:Envelope xmlns:s="http://www.w3.org/2003/05/soap-envelope">`+hdr+`<s:Body><tev:CreatePullPointSubscription xmlns:tev="http://www.onvif.org/ver10/events/wsdl"><tev:InitialTerminationTime>PT60S</tev:InitialTerminationTime></tev:CreatePullPointSubscription></s:Body></s:Envelope>`)
	if code != 200 || !strings.Contains(body, "/subscription/sub-1") {
		t.Fatalf("CreatePullPointSubscription unexpected: %d %s", code, body)
	}

	// Publish motion event and pull it
	srv.Events.PublishMotion(true, time.Now().UTC())
	code, body = soapPost(t, base+"/onvif/events_service/subscription/sub-1",
		`<s:Envelope xmlns:s="http://www.w3.org/2003/05/soap-envelope">`+hdr+`<s:Body><tev:PullMessages xmlns:tev="http://www.onvif.org/ver10/events/wsdl"><tev:Timeout>PT2S</tev:Timeout><tev:MessageLimit>10</tev:MessageLimit></tev:PullMessages></s:Body></s:Envelope>`)
	if code != 200 || !strings.Contains(body, `Value="true"`) || !strings.Contains(body, "CellMotionDetector/Motion") {
		t.Fatalf("PullMessages missing motion event: %d %s", code, body)
	}

	// 7. Snapshot endpoint returns JPEG
	resp, err := http.Get(base + "/snapshot/main")
	if err != nil {
		t.Fatalf("GET /snapshot/main failed: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 || resp.Header.Get("Content-Type") != "image/jpeg" {
		t.Fatalf("snapshot response unexpected: %d %s", resp.StatusCode, resp.Header.Get("Content-Type"))
	}

	// 8. GetDeviceInformation reports clean DVR Model (not channel name or -CHxx) while SerialNumber stays unique
	code, body = soapPost(t, base+"/onvif/device_service",
		`<s:Envelope xmlns:s="http://www.w3.org/2003/05/soap-envelope">`+hdr+`<s:Body><tds:GetDeviceInformation xmlns:tds="http://www.onvif.org/ver10/device/wsdl"/></s:Body></s:Envelope>`)
	if code != 200 || !strings.Contains(body, "<tds:Model>DS-7216HUHI-K2</tds:Model>") || !strings.Contains(body, "<tds:SerialNumber>DS7216-CH05</tds:SerialNumber>") {
		t.Fatalf("GetDeviceInformation model/serial unexpected: %d %s", code, body)
	}

	// 9. WS-Discovery ProbeMatch fits well under 1232-byte IPv6/IPv4 safe UDP MTU and reports clean model in name/ scope
	pm := BuildProbeMatch(id, "urn:uuid:11111111-2222-3333-4444-555555555555")
	if len(pm) > 1232 {
		t.Errorf("ProbeMatch datagram too large (%d bytes > 1232)", len(pm))
	}
	if !strings.Contains(string(pm), id.Channel.UUID) || !strings.Contains(string(pm), id.deviceServiceURL()) {
		t.Errorf("ProbeMatch missing UUID or XAddr: %s", string(pm))
	}
	if !strings.Contains(string(pm), "onvif://www.onvif.org/name/DS-7216HUHI-K2") || strings.Contains(string(pm), "Side%20Alley") {
		t.Errorf("ProbeMatch name/ scope should use DVR model, not per-channel name: %s", string(pm))
	}
}
