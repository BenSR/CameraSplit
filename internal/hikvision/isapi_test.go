package hikvision

import (
	"context"
	"crypto/md5"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestDigestAuthAndISAPIDiscovery(t *testing.T) {
	const (
		wantUser = "admin"
		wantPass = "HikTest123!"
		realm    = "DS-7216HUHI-K2"
		nonce    = "4f8a9c1234567890abcdef"
	)

	verifyDigest := func(r *http.Request) bool {
		auth := r.Header.Get("Authorization")
		if !strings.HasPrefix(auth, "Digest ") {
			return false
		}
		ch := parseDigestChallenge(auth)
		// parseDigestChallenge captures realm/nonce/qop; parse username, uri, nc, cnonce, response manually
		params := map[string]string{}
		for _, part := range strings.Split(strings.TrimPrefix(auth, "Digest "), ",") {
			kv := strings.SplitN(strings.TrimSpace(part), "=", 2)
			if len(kv) == 2 {
				params[strings.ToLower(strings.TrimSpace(kv[0]))] = strings.Trim(strings.TrimSpace(kv[1]), `"`)
			}
		}
		if params["username"] != wantUser || ch.Realm != realm || ch.Nonce != nonce {
			return false
		}
		md5Hex := func(s string) string {
			sum := md5.Sum([]byte(s))
			return hex.EncodeToString(sum[:])
		}
		ha1 := md5Hex(wantUser + ":" + realm + ":" + wantPass)
		ha2 := md5Hex(r.Method + ":" + params["uri"])
		wantResp := md5Hex(fmt.Sprintf("%s:%s:%s:%s:%s:%s", ha1, nonce, params["nc"], params["cnonce"], params["qop"], ha2))
		return params["response"] == wantResp
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !verifyDigest(r) {
			w.Header().Set("WWW-Authenticate", fmt.Sprintf(`Digest realm="%s", nonce="%s", qop="auth", algorithm=MD5`, realm, nonce))
			http.Error(w, "Unauthorized", http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case "/ISAPI/System/deviceInfo":
			w.Header().Set("Content-Type", "application/xml")
			_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?>
<DeviceInfo version="2.0" xmlns="http://www.hikvision.com/ver20/XMLSchema">
  <deviceName>Garage DVR</deviceName>
  <model>DS-7216HUHI-K2</model>
  <serialNumber>DS-7216HUHI-K21620210101AAWR99887766</serialNumber>
  <macAddress>a4:14:37:11:22:33</macAddress>
  <firmwareVersion>V4.30.210</firmwareVersion>
</DeviceInfo>`))
		case "/ISAPI/System/Video/inputs/channels":
			w.Header().Set("Content-Type", "application/xml")
			_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?>
<VideoInputChannelList version="2.0">
  <VideoInputChannel>
    <id>1</id><inputPort>1</inputPort><videoInputEnabled>true</videoInputEnabled>
    <name>Front Gate</name><videoFormat>PAL</videoFormat><resDesc>1080P@25</resDesc>
  </VideoInputChannel>
  <VideoInputChannel>
    <id>2</id><inputPort>2</inputPort><videoInputEnabled>true</videoInputEnabled>
    <name>Backyard</name><videoFormat>PAL</videoFormat><resDesc>5MP@12</resDesc>
  </VideoInputChannel>
  <VideoInputChannel>
    <id>3</id><inputPort>3</inputPort><videoInputEnabled>true</videoInputEnabled>
    <name>Camera 03</name><videoFormat>NO VIDEO</videoFormat><resDesc>NO VIDEO</resDesc>
  </VideoInputChannel>
</VideoInputChannelList>`))
		case "/ISAPI/Streaming/channels":
			w.Header().Set("Content-Type", "application/xml")
			_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?>
<StreamingChannelList version="2.0">
  <StreamingChannel>
    <id>101</id><channelName>Front Gate</channelName><enabled>true</enabled>
    <Video>
      <enabled>true</enabled><videoInputChannelID>1</videoInputChannelID>
      <videoCodecType>H.264</videoCodecType><videoResolutionWidth>1920</videoResolutionWidth>
      <videoResolutionHeight>1080</videoResolutionHeight><vbrUpperCap>4096</vbrUpperCap>
      <maxFrameRate>2500</maxFrameRate><SmartCodec><enabled>false</enabled></SmartCodec>
    </Video>
  </StreamingChannel>
  <StreamingChannel>
    <id>102</id><channelName>Front Gate</channelName><enabled>true</enabled>
    <Video>
      <enabled>true</enabled><videoInputChannelID>1</videoInputChannelID>
      <videoCodecType>H.264</videoCodecType><videoResolutionWidth>704</videoResolutionWidth>
      <videoResolutionHeight>576</videoResolutionHeight><vbrUpperCap>512</vbrUpperCap>
      <maxFrameRate>1500</maxFrameRate>
    </Video>
  </StreamingChannel>
  <StreamingChannel>
    <id>201</id><channelName>Backyard</channelName><enabled>true</enabled>
    <Video>
      <enabled>true</enabled><videoInputChannelID>2</videoInputChannelID>
      <videoCodecType>H.265</videoCodecType><videoResolutionWidth>2560</videoResolutionWidth>
      <videoResolutionHeight>1944</videoResolutionHeight><vbrUpperCap>6144</vbrUpperCap>
      <maxFrameRate>1200</maxFrameRate><SmartCodec><enabled>true</enabled></SmartCodec>
    </Video>
  </StreamingChannel>
</StreamingChannelList>`))
		case "/ISAPI/Event/notification/alertStream":
			w.Header().Set("Content-Type", "multipart/mixed; boundary=boundary")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("--boundary\r\nContent-Type: application/xml\r\n\r\n" +
				`<EventNotificationAlert version="2.0"><channelID>2</channelID><eventType>VMD</eventType><eventState>active</eventState><eventDescription>Motion alarm</eventDescription></EventNotificationAlert>` +
				"\r\n--boundary--\r\n"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	u, _ := url.Parse(srv.URL)
	port, _ := strconv.Atoi(u.Port())

	client := NewClient(u.Hostname(), port, 554, wantUser, wantPass, 5*time.Second)
	res, err := client.Discover(context.Background())
	if err != nil {
		t.Fatalf("Discover failed: %v", err)
	}
	if res.Device.Model != "DS-7216HUHI-K2" {
		t.Errorf("model = %q, want DS-7216HUHI-K2", res.Device.Model)
	}
	if len(res.Channels) != 3 {
		t.Fatalf("expected 3 channels, got %d", len(res.Channels))
	}
	if res.Channels[0].Name != "Front Gate" || res.Channels[0].MainStream.FPS != 25 || !res.Channels[0].SignalPresent {
		t.Errorf("ch1 unexpected: %+v", res.Channels[0])
	}
	if len(res.Channels[1].Warnings) < 2 {
		t.Errorf("expected H.265 + SmartCodec warnings on ch2, got: %v", res.Channels[1].Warnings)
	}
	if res.Channels[2].SignalPresent {
		t.Errorf("ch3 should have SignalPresent=false for NO VIDEO")
	}

	// Test AlertStreamListener demux
	gotCh := make(chan MotionEvent, 1)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	listener := NewAlertStreamListener(u.Hostname(), port, wantUser, wantPass, func(ev MotionEvent) {
		select {
		case gotCh <- ev:
		default:
		}
		cancel()
	}, nil)
	go listener.Run(ctx)

	select {
	case ev := <-gotCh:
		if ev.ChannelID != 2 || !ev.Active || ev.EventType != "VMD" {
			t.Errorf("unexpected motion event: %+v", ev)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for alertStream motion event")
	}
}
