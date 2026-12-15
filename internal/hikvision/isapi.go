package hikvision

import (
	"context"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/BenSR/CameraSplit/internal/config"
)

// Client communicates with a Hikvision DVR (such as DS-7216HUHI-K2) over ISAPI HTTP.
type Client struct {
	Host     string
	HTTPPort int
	RTSPPort int
	digest   *DigestClient
}

// DeviceInfo represents /ISAPI/System/deviceInfo.
type DeviceInfo struct {
	DeviceName           string `xml:"deviceName" json:"device_name"`
	Model                string `xml:"model" json:"model"`
	SerialNumber         string `xml:"serialNumber" json:"serial_number"`
	MACAddress           string `xml:"macAddress" json:"mac_address"`
	FirmwareVersion      string `xml:"firmwareVersion" json:"firmware_version"`
	FirmwareReleasedDate string `xml:"firmwareReleasedDate" json:"firmware_released_date"`
	DeviceType           string `xml:"deviceType" json:"device_type"`
}

// DiscoveredChannel summarizes one DVR video channel discovered via ISAPI.
type DiscoveredChannel struct {
	ID            int                        `json:"id"`
	Name          string                     `json:"name"`
	SignalPresent bool                       `json:"signal_present"`
	VideoFormat   string                     `json:"video_format,omitempty"`
	ResDesc       string                     `json:"res_desc,omitempty"`
	MainStream    config.StreamProfileConfig `json:"main_stream"`
	SubStream     *config.StreamProfileConfig `json:"sub_stream,omitempty"`
	Warnings      []string                   `json:"warnings,omitempty"`
}

// DiscoveryResult contains the full ISAPI discovery output from the DVR.
type DiscoveryResult struct {
	Device   DeviceInfo          `json:"device"`
	Channels []DiscoveredChannel `json:"channels"`
	Warnings []string            `json:"warnings,omitempty"`
}

// NewClient constructs a Hikvision ISAPI client.
func NewClient(host string, httpPort, rtspPort int, username, password string, timeout time.Duration) *Client {
	if httpPort <= 0 {
		httpPort = 80
	}
	if rtspPort <= 0 {
		rtspPort = 554
	}
	if timeout <= 0 {
		timeout = 8 * time.Second
	}
	httpClient := &http.Client{Timeout: timeout}
	return &Client{
		Host:     host,
		HTTPPort: httpPort,
		RTSPPort: rtspPort,
		digest:   NewDigestClient(httpClient, username, password),
	}
}

func (c *Client) baseURL() string {
	return fmt.Sprintf("http://%s:%d", c.Host, c.HTTPPort)
}

func (c *Client) getXML(ctx context.Context, path string, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL()+path, nil)
	if err != nil {
		return err
	}
	resp, err := c.digest.Do(req)
	if err != nil {
		return fmt.Errorf("ISAPI GET %s failed: %w", path, err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return fmt.Errorf("reading ISAPI %s response: %w", path, err)
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("ISAPI GET %s returned HTTP %d: %s", path, resp.StatusCode, strings.TrimSpace(string(body)))
	}
	if err := xml.Unmarshal(body, out); err != nil {
		return fmt.Errorf("parsing ISAPI XML from %s: %w", path, err)
	}
	return nil
}

// GetDeviceInfo fetches /ISAPI/System/deviceInfo.
func (c *Client) GetDeviceInfo(ctx context.Context) (*DeviceInfo, error) {
	var info DeviceInfo
	if err := c.getXML(ctx, "/ISAPI/System/deviceInfo", &info); err != nil {
		return nil, err
	}
	return &info, nil
}

// FetchSnapshot fetches a raw JPEG snapshot from the given ISAPI path (e.g. /ISAPI/Streaming/channels/101/picture).
func (c *Client) FetchSnapshot(ctx context.Context, path string) ([]byte, string, error) {
	if !strings.HasPrefix(path, "/") {
		path = "/" + path
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL()+path, nil)
	if err != nil {
		return nil, "", err
	}
	resp, err := c.digest.Do(req)
	if err != nil {
		return nil, "", fmt.Errorf("snapshot fetch %s: %w", path, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, "", fmt.Errorf("snapshot %s returned HTTP %d", path, resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, 10<<20))
	if err != nil {
		return nil, "", fmt.Errorf("reading snapshot body: %w", err)
	}
	ct := resp.Header.Get("Content-Type")
	if ct == "" {
		ct = "image/jpeg"
	}
	return data, ct, nil
}

type xmlVideoInputList struct {
	Channels []xmlVideoInputChannel `xml:"VideoInputChannel"`
}

type xmlVideoInputChannel struct {
	ID                int    `xml:"id"`
	InputPort         int    `xml:"inputPort"`
	VideoInputEnabled bool   `xml:"videoInputEnabled"`
	Name              string `xml:"name"`
	VideoFormat       string `xml:"videoFormat"`
	ResDesc           string `xml:"resDesc"`
}

type xmlInputProxyList struct {
	Channels []xmlInputProxyChannel `xml:"InputProxyChannel"`
}

type xmlInputProxyChannel struct {
	ID   int    `xml:"id"`
	Name string `xml:"name"`
}

type xmlStreamingChannelList struct {
	Channels []xmlStreamingChannel `xml:"StreamingChannel"`
}

type xmlStreamingChannel struct {
	ID          string `xml:"id"`
	ChannelName string `xml:"channelName"`
	Enabled     bool   `xml:"enabled"`
	Video       struct {
		Enabled             bool   `xml:"enabled"`
		VideoInputChannelID int    `xml:"videoInputChannelID"`
		VideoCodecType      string `xml:"videoCodecType"`
		Width               int    `xml:"videoResolutionWidth"`
		Height              int    `xml:"videoResolutionHeight"`
		ConstantBitRate     int    `xml:"constantBitRate"`
		VBRUpperCap         int    `xml:"vbrUpperCap"`
		MaxFrameRate        int    `xml:"maxFrameRate"`
		SmartCodec          struct {
			Enabled bool `xml:"enabled"`
		} `xml:"SmartCodec"`
	} `xml:"Video"`
	Audio struct {
		Enabled bool `xml:"enabled"`
	} `xml:"Audio"`
}

// Discover queries the Hikvision DVR/NVR for device metadata, analog BNC inputs,
// hybrid/NVR IP proxy channels, and main/sub streaming profiles, flagging UniFi Protect
// compatibility issues (such as H.265 / Smart Codec).
func (c *Client) Discover(ctx context.Context) (*DiscoveryResult, error) {
	devInfo, err := c.GetDeviceInfo(ctx)
	if err != nil {
		return nil, err
	}

	res := &DiscoveryResult{
		Device: *devInfo,
	}

	byID := make(map[int]*DiscoveredChannel)
	ensureChannel := func(id int) *DiscoveredChannel {
		ch, ok := byID[id]
		if !ok {
			def := config.DefaultHikvisionChannel(id, config.NetworkModeMultiPort)
			ch = &DiscoveredChannel{
				ID:            id,
				Name:          def.Name,
				SignalPresent: true,
				MainStream:    def.MainStream,
				SubStream:     def.SubStream,
			}
			byID[id] = ch
		}
		return ch
	}

	// 1. Fetch analog BNC video input channel names and video signal status.
	var inputs xmlVideoInputList
	if err := c.getXML(ctx, "/ISAPI/System/Video/inputs/channels", &inputs); err != nil {
		res.Warnings = append(res.Warnings, fmt.Sprintf("Could not read /ISAPI/System/Video/inputs/channels (%v); falling back to streaming channels.", err))
	} else {
		for _, in := range inputs.Channels {
			id := in.ID
			if id <= 0 {
				id = in.InputPort
			}
			if id <= 0 {
				continue
			}
			ch := ensureChannel(id)
			if name := strings.TrimSpace(in.Name); name != "" {
				ch.Name = name
			}
			ch.VideoFormat = strings.TrimSpace(in.VideoFormat)
			ch.ResDesc = strings.TrimSpace(in.ResDesc)
			// Hikvision reports resDesc="NO VIDEO" or videoFormat="NO VIDEO" when BNC has no camera attached.
			noVid := strings.EqualFold(ch.ResDesc, "NO VIDEO") || strings.EqualFold(ch.VideoFormat, "NO VIDEO")
			ch.SignalPresent = !noVid
		}
	}

	// 1b. Best-effort fetch of hybrid/NVR IP proxy channels (e.g. IP channels 17-32 on hybrid DVRs or NVR channels).
	var proxyInputs xmlInputProxyList
	if err := c.getXML(ctx, "/ISAPI/ContentMgmt/InputProxy/channels", &proxyInputs); err == nil {
		for _, pc := range proxyInputs.Channels {
			if pc.ID <= 0 {
				continue
			}
			// On Hikvision hybrid DVRs, IP channels may use IDs 1..N mapped to streaming channel (32+ID) or direct IDs;
			// only update name if streaming channel or matching channel exists, or register if not colliding with analog BNCs.
			if existing, ok := byID[pc.ID]; ok {
				if name := strings.TrimSpace(pc.Name); name != "" && existing.Name == fmt.Sprintf("Camera %02d", pc.ID) {
					existing.Name = name
				}
			}
		}
	}

	// 2. Fetch streaming channels (101/102 .. N01/N02) for exact resolution, fps, bitrate, codec.
	var streams xmlStreamingChannelList
	if err := c.getXML(ctx, "/ISAPI/Streaming/channels", &streams); err != nil {
		res.Warnings = append(res.Warnings, fmt.Sprintf("Could not read /ISAPI/Streaming/channels (%v); using default channel profiles.", err))
	} else {
		for _, sc := range streams.Channels {
			streamID, err := strconv.Atoi(strings.TrimSpace(sc.ID))
			if err != nil || streamID < 101 {
				continue
			}
			chID := streamID / 100
			streamType := streamID % 100 // 1 = main, 2 = sub, 3 = third
			if chID < 1 || chID > config.MaxChannels || (streamType != 1 && streamType != 2) {
				continue
			}

			ch := ensureChannel(chID)
			if ch.Name == fmt.Sprintf("Camera %02d", chID) && strings.TrimSpace(sc.ChannelName) != "" {
				ch.Name = strings.TrimSpace(sc.ChannelName)
			}

			fps := normalizeHikvisionFPS(sc.Video.MaxFrameRate)
			bitrate := sc.Video.VBRUpperCap
			if bitrate <= 0 {
				bitrate = sc.Video.ConstantBitRate
			}
			codec := normalizeCodec(sc.Video.VideoCodecType)

			profile := config.StreamProfileConfig{
				RTSPPath:     fmt.Sprintf("/Streaming/Channels/%d", streamID),
				SnapshotPath: fmt.Sprintf("/ISAPI/Streaming/channels/%d/picture", streamID),
				Width:        sc.Video.Width,
				Height:       sc.Video.Height,
				FPS:          fps,
				Bitrate:      bitrate,
				Codec:        codec,
				Audio:        sc.Audio.Enabled,
			}

			if streamType == 1 {
				profile.Quality = 4
				if profile.Width <= 0 {
					profile.Width = 1920
				}
				if profile.Height <= 0 {
					profile.Height = 1080
				}
				if profile.Bitrate <= 0 {
					profile.Bitrate = 4096
				}
				ch.MainStream = profile
			} else {
				profile.Quality = 1
				if profile.Width <= 0 {
					profile.Width = 704
				}
				if profile.Height <= 0 {
					profile.Height = 576
				}
				if profile.Bitrate <= 0 {
					profile.Bitrate = 512
				}
				pCopy := profile
				ch.SubStream = &pCopy
			}

			streamLabel := "main"
			if streamType == 2 {
				streamLabel = "sub"
			}
			if codec == "H265" {
				ch.Warnings = append(ch.Warnings,
					fmt.Sprintf("%s stream uses H.265 — UniFi Protect third-party ONVIF requires H.264. Switch channel %d %s stream to H.264 on the DS-7216HUHI-K2 (Configuration -> Video/Audio -> Video).", streamLabel, chID, streamLabel))
			}
			if sc.Video.SmartCodec.Enabled {
				ch.Warnings = append(ch.Warnings,
					fmt.Sprintf("%s stream has Hikvision Smart Codec (H.264+/H.265+) enabled — disable it for reliable UniFi Protect playback.", streamLabel))
			}
		}
	}

	// If neither endpoint returned channels, fall back to standard 16 channels for DS-7216HUHI-K2.
	if len(byID) == 0 {
		for chID := 1; chID <= config.DefaultChannelCount; chID++ {
			ensureChannel(chID)
		}
	}

	ids := make([]int, 0, len(byID))
	for id := range byID {
		ids = append(ids, id)
	}
	sort.Ints(ids)
	for _, id := range ids {
		res.Channels = append(res.Channels, *byID[id])
	}

	return res, nil
}

// ApplyDiscovery merges ISAPI discovery results into an existing Config while preserving
// existing channel MACs, UUIDs, bind IPs, and ports so already-adopted UniFi Protect cameras remain intact.
func ApplyDiscovery(cfg *config.Config, disc *DiscoveryResult) {
	if disc == nil {
		return
	}
	if disc.Device.Model != "" {
		cfg.DVR.Model = disc.Device.Model
	}
	if disc.Device.FirmwareVersion != "" {
		cfg.ONVIF.FirmwareVersion = disc.Device.FirmwareVersion
	}

	existing := make(map[int]config.ChannelConfig, len(cfg.Channels))
	for _, ch := range cfg.Channels {
		existing[ch.ID] = ch
	}

	updated := make([]config.ChannelConfig, 0, len(disc.Channels))
	for _, dch := range disc.Channels {
		ch, ok := existing[dch.ID]
		if !ok {
			ch = config.DefaultHikvisionChannel(dch.ID, cfg.Network.Mode)
		}
		if dch.Name != "" {
			ch.Name = dch.Name
		}
		ch.Enabled = dch.SignalPresent
		ch.MainStream = dch.MainStream
		ch.SubStream = dch.SubStream
		updated = append(updated, ch)
	}
	cfg.Channels = updated
	cfg.ApplyDefaults()
}

func normalizeHikvisionFPS(raw int) int {
	if raw <= 0 {
		return 15
	}
	if raw > 100 {
		fps := (raw + 50) / 100
		if fps < 1 {
			return 1
		}
		return fps
	}
	return raw
}

func normalizeCodec(raw string) string {
	s := strings.ToUpper(strings.ReplaceAll(strings.TrimSpace(raw), ".", ""))
	switch {
	case strings.Contains(s, "265"), strings.Contains(s, "HEVC"):
		return "H265"
	case strings.Contains(s, "MJPEG"), strings.Contains(s, "JPEG"):
		return "JPEG"
	default:
		return "H264"
	}
}
