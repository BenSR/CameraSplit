package onvif

import (
	"bytes"
	"encoding/xml"
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/BenSR/CameraSplit/internal/config"
)

const (
	ProfileMainToken = "Profile_Main"
	ProfileSubToken  = "Profile_Sub"
)

// CameraIdentity holds the static ONVIF identity parameters for one virtual camera.
type CameraIdentity struct {
	Channel         config.ChannelConfig
	AdvertiseIP     string
	Manufacturer    string
	Model           string
	FirmwareVersion string
	SerialNumber    string
	HardwareID      string
	Username        string
	RTSPMode        string
	EventsEnabled   bool
}

func (id CameraIdentity) deviceServiceURL() string {
	return fmt.Sprintf("http://%s:%d/onvif/device_service", id.AdvertiseIP, id.Channel.ONVIFPort)
}

func (id CameraIdentity) mediaServiceURL() string {
	return fmt.Sprintf("http://%s:%d/onvif/media_service", id.AdvertiseIP, id.Channel.ONVIFPort)
}

func (id CameraIdentity) eventsServiceURL() string {
	return fmt.Sprintf("http://%s:%d/onvif/events_service", id.AdvertiseIP, id.Channel.ONVIFPort)
}

func (id CameraIdentity) videoSourceToken() string {
	return fmt.Sprintf("VideoSource_%d", id.Channel.ID)
}

func (id CameraIdentity) videoSourceCfgToken() string {
	return fmt.Sprintf("VideoSourceConfig_%d", id.Channel.ID)
}

func (id CameraIdentity) streamURI(profileToken string) string {
	isSub := profileToken == ProfileSubToken && id.Channel.SubStream != nil
	var path string
	if id.RTSPMode == config.RTSPModeRewrite {
		if isSub {
			path = fmt.Sprintf("/ch%d/sub", id.Channel.ID)
		} else {
			path = fmt.Sprintf("/ch%d/main", id.Channel.ID)
		}
	} else {
		if isSub {
			path = id.Channel.SubStream.RTSPPath
		} else {
			path = id.Channel.MainStream.RTSPPath
		}
	}
	if !strings.HasPrefix(path, "/") {
		path = "/" + path
	}
	return fmt.Sprintf("rtsp://%s:%d%s", id.AdvertiseIP, id.Channel.RTSPPort, path)
}

func (id CameraIdentity) snapshotURI(profileToken string) string {
	if profileToken == ProfileSubToken && id.Channel.SubStream != nil {
		return fmt.Sprintf("http://%s:%d/snapshot/sub", id.AdvertiseIP, id.Channel.ONVIFPort)
	}
	return fmt.Sprintf("http://%s:%d/snapshot/main", id.AdvertiseIP, id.Channel.ONVIFPort)
}

func (id CameraIdentity) scopes() []string {
	cleanMAC := strings.ToUpper(strings.ReplaceAll(id.Channel.MAC, ":", ""))
	model := strings.TrimSpace(id.Model)
	if model == "" {
		model = config.DefaultModel
	}
	return []string{
		"onvif://www.onvif.org/type/video_encoder",
		"onvif://www.onvif.org/Profile/Streaming",
		"onvif://www.onvif.org/hardware/" + url.PathEscape(model),
		"onvif://www.onvif.org/name/" + url.PathEscape(model),
		"onvif://www.onvif.org/MAC/" + cleanMAC,
	}
}

func xmlEsc(s string) string {
	var buf bytes.Buffer
	_ = xml.EscapeText(&buf, []byte(s))
	return buf.String()
}

func wrapSOAP(body string) string {
	return `<?xml version="1.0" encoding="UTF-8"?>` +
		`<s:Envelope xmlns:s="http://www.w3.org/2003/05/soap-envelope" ` +
		`xmlns:tds="http://www.onvif.org/ver10/device/wsdl" ` +
		`xmlns:trt="http://www.onvif.org/ver10/media/wsdl" ` +
		`xmlns:tev="http://www.onvif.org/ver10/events/wsdl" ` +
		`xmlns:tt="http://www.onvif.org/ver10/schema" ` +
		`xmlns:ter="http://www.onvif.org/ver10/error" ` +
		`xmlns:wsnt="http://docs.oasis-open.org/wsn/b-2" ` +
		`xmlns:wsa="http://www.w3.org/2005/08/addressing" ` +
		`xmlns:tns1="http://www.onvif.org/ver10/topics">` +
		`<s:Body>` + body + `</s:Body></s:Envelope>`
}

func soapFault(code, subcode, reason string) string {
	return wrapSOAP(fmt.Sprintf(
		`<s:Fault><s:Code><s:Value>s:%s</s:Value><s:Subcode><s:Value>%s</s:Value></s:Subcode></s:Code>`+
			`<s:Reason><s:Text xml:lang="en">%s</s:Text></s:Reason></s:Fault>`,
		xmlEsc(code), xmlEsc(subcode), xmlEsc(reason),
	))
}

func renderGetSystemDateAndTime(now time.Time) string {
	utc := now.UTC()
	local := now.Local()
	return wrapSOAP(fmt.Sprintf(
		`<tds:GetSystemDateAndTimeResponse><tds:SystemDateAndTime>`+
			`<tt:DateTimeType>NTP</tt:DateTimeType>`+
			`<tt:DaylightSavings>false</tt:DaylightSavings>`+
			`<tt:TimeZone><tt:TZ>UTC0</tt:TZ></tt:TimeZone>`+
			`<tt:UTCDateTime>`+
			`<tt:Time><tt:Hour>%d</tt:Hour><tt:Minute>%d</tt:Minute><tt:Second>%d</tt:Second></tt:Time>`+
			`<tt:Date><tt:Year>%d</tt:Year><tt:Month>%d</tt:Month><tt:Day>%d</tt:Day></tt:Date>`+
			`</tt:UTCDateTime>`+
			`<tt:LocalDateTime>`+
			`<tt:Time><tt:Hour>%d</tt:Hour><tt:Minute>%d</tt:Minute><tt:Second>%d</tt:Second></tt:Time>`+
			`<tt:Date><tt:Year>%d</tt:Year><tt:Month>%d</tt:Month><tt:Day>%d</tt:Day></tt:Date>`+
			`</tt:LocalDateTime>`+
			`</tds:SystemDateAndTime></tds:GetSystemDateAndTimeResponse>`,
		utc.Hour(), utc.Minute(), utc.Second(), utc.Year(), int(utc.Month()), utc.Day(),
		local.Hour(), local.Minute(), local.Second(), local.Year(), int(local.Month()), local.Day(),
	))
}

func renderGetDeviceInformation(id CameraIdentity) string {
	model := strings.TrimSpace(id.Model)
	if model == "" {
		model = config.DefaultModel
	}
	return wrapSOAP(fmt.Sprintf(
		`<tds:GetDeviceInformationResponse>`+
			`<tds:Manufacturer>%s</tds:Manufacturer>`+
			`<tds:Model>%s</tds:Model>`+
			`<tds:FirmwareVersion>%s</tds:FirmwareVersion>`+
			`<tds:SerialNumber>%s</tds:SerialNumber>`+
			`<tds:HardwareId>%s</tds:HardwareId>`+
			`</tds:GetDeviceInformationResponse>`,
		xmlEsc(id.Manufacturer),
		xmlEsc(model),
		xmlEsc(id.FirmwareVersion),
		xmlEsc(id.SerialNumber),
		xmlEsc(id.HardwareID),
	))
}

func renderGetCapabilities(id CameraIdentity, category string) string {
	cat := strings.ToLower(strings.TrimSpace(category))
	all := cat == "" || cat == "all"

	var b strings.Builder
	b.WriteString(`<tds:GetCapabilitiesResponse><tds:Capabilities>`)

	if all || cat == "device" {
		b.WriteString(fmt.Sprintf(
			`<tt:Device><tt:XAddr>%s</tt:XAddr>`+
				`<tt:Network><tt:IPFilter>false</tt:IPFilter><tt:ZeroConfiguration>false</tt:ZeroConfiguration>`+
				`<tt:IPVersion6>false</tt:IPVersion6><tt:DynDNS>false</tt:DynDNS></tt:Network>`+
				`<tt:System><tt:DiscoveryResolve>false</tt:DiscoveryResolve><tt:DiscoveryBye>true</tt:DiscoveryBye>`+
				`<tt:RemoteDiscovery>false</tt:RemoteDiscovery><tt:SystemBackup>false</tt:SystemBackup>`+
				`<tt:SystemLogging>false</tt:SystemLogging><tt:FirmwareUpgrade>false</tt:FirmwareUpgrade>`+
				`<tt:SupportedVersions><tt:Major>2</tt:Major><tt:Minor>40</tt:Minor></tt:SupportedVersions></tt:System>`+
				`<tt:IO><tt:InputConnectors>0</tt:InputConnectors><tt:RelayOutputs>0</tt:RelayOutputs></tt:IO>`+
				`<tt:Security><tt:TLS1.1>false</tt:TLS1.1><tt:TLS1.2>false</tt:TLS1.2><tt:OnboardKeyGeneration>false</tt:OnboardKeyGeneration>`+
				`<tt:AccessPolicyConfig>false</tt:AccessPolicyConfig><tt:X.509Token>false</tt:X.509Token>`+
				`<tt:SAMLToken>false</tt:SAMLToken><tt:KerberosToken>false</tt:KerberosToken><tt:RELToken>false</tt:RELToken></tt:Security>`+
				`</tt:Device>`,
			xmlEsc(id.deviceServiceURL()),
		))
	}

	if id.EventsEnabled && (all || cat == "events") {
		b.WriteString(fmt.Sprintf(
			`<tt:Events><tt:XAddr>%s</tt:XAddr>`+
				`<tt:WSSubscriptionPolicySupport>false</tt:WSSubscriptionPolicySupport>`+
				`<tt:WSPullPointSupport>true</tt:WSPullPointSupport>`+
				`<tt:WSPausableSubscriptionManagerInterfaceSupport>false</tt:WSPausableSubscriptionManagerInterfaceSupport>`+
				`</tt:Events>`,
			xmlEsc(id.eventsServiceURL()),
		))
	}

	if all || cat == "media" {
		b.WriteString(fmt.Sprintf(
			`<tt:Media><tt:XAddr>%s</tt:XAddr>`+
				`<tt:StreamingCapabilities><tt:RTPMulticast>false</tt:RTPMulticast>`+
				`<tt:RTP_TCP>true</tt:RTP_TCP><tt:RTP_RTSP_TCP>true</tt:RTP_RTSP_TCP></tt:StreamingCapabilities>`+
				`<tt:Extension><tt:ProfileCapabilities><tt:MaximumNumberOfProfiles>2</tt:MaximumNumberOfProfiles></tt:ProfileCapabilities></tt:Extension>`+
				`</tt:Media>`,
			xmlEsc(id.mediaServiceURL()),
		))
	}

	b.WriteString(`</tds:Capabilities></tds:GetCapabilitiesResponse>`)
	return wrapSOAP(b.String())
}

func renderGetServices(id CameraIdentity, includeCap bool) string {
	var b strings.Builder
	b.WriteString(`<tds:GetServicesResponse>`)

	// Device Service
	b.WriteString(fmt.Sprintf(
		`<tds:Service><tds:Namespace>http://www.onvif.org/ver10/device/wsdl</tds:Namespace><tds:XAddr>%s</tds:XAddr>`,
		xmlEsc(id.deviceServiceURL()),
	))
	if includeCap {
		b.WriteString(`<tds:Capabilities><tds:Capabilities>` +
			`<tds:Network IPFilter="false" ZeroConfiguration="false" IPVersion6="false" DynDNS="false"/>` +
			`<tds:Security TLS1.0="false" TLS1.1="false" TLS1.2="false" OnboardKeyGeneration="false" AccessPolicyConfig="false" DefaultAccessPolicy="false" Dot1X="false" RemoteUserHandling="false" X.509Token="false" SAMLToken="false" KerberosToken="false" UsernameToken="true" HttpDigest="true" RELToken="false"/>` +
			`<tds:System DiscoveryResolve="false" DiscoveryBye="true" RemoteDiscovery="false" SystemBackup="false" SystemLogging="false" FirmwareUpgrade="false"/>` +
			`</tds:Capabilities></tds:Capabilities>`)
	}
	b.WriteString(`<tds:Version><tt:Major>2</tt:Major><tt:Minor>40</tt:Minor></tds:Version></tds:Service>`)

	// Media Service
	b.WriteString(fmt.Sprintf(
		`<tds:Service><tds:Namespace>http://www.onvif.org/ver10/media/wsdl</tds:Namespace><tds:XAddr>%s</tds:XAddr>`,
		xmlEsc(id.mediaServiceURL()),
	))
	if includeCap {
		b.WriteString(`<tds:Capabilities><trt:Capabilities SnapshotUri="true" Rotation="false" VideoSourceMode="false" OSD="false">` +
			`<trt:ProfileCapabilities MaximumNumberOfProfiles="2"/>` +
			`<trt:StreamingCapabilities RTPMulticast="false" RTP_TCP="true" RTP_RTSP_TCP="true"/>` +
			`</trt:Capabilities></tds:Capabilities>`)
	}
	b.WriteString(`<tds:Version><tt:Major>2</tt:Major><tt:Minor>40</tt:Minor></tds:Version></tds:Service>`)

	// Events Service
	if id.EventsEnabled {
		b.WriteString(fmt.Sprintf(
			`<tds:Service><tds:Namespace>http://www.onvif.org/ver10/events/wsdl</tds:Namespace><tds:XAddr>%s</tds:XAddr>`,
			xmlEsc(id.eventsServiceURL()),
		))
		if includeCap {
			b.WriteString(`<tds:Capabilities><tev:Capabilities WSSubscriptionPolicySupport="false" WSPullPointSupport="true" WSPausableSubscriptionManagerInterfaceSupport="false" MaxNotificationProducers="4" MaxPullPoints="32"/></tds:Capabilities>`)
		}
		b.WriteString(`<tds:Version><tt:Major>2</tt:Major><tt:Minor>40</tt:Minor></tds:Version></tds:Service>`)
	}

	b.WriteString(`</tds:GetServicesResponse>`)
	return wrapSOAP(b.String())
}

func renderGetDeviceServiceCapabilities() string {
	return wrapSOAP(`<tds:GetServiceCapabilitiesResponse><tds:Capabilities>` +
		`<tds:Network IPFilter="false" ZeroConfiguration="false" IPVersion6="false" DynDNS="false"/>` +
		`<tds:Security UsernameToken="true" HttpDigest="true"/>` +
		`<tds:System DiscoveryResolve="false" DiscoveryBye="true" RemoteDiscovery="false"/>` +
		`</tds:Capabilities></tds:GetServiceCapabilitiesResponse>`)
}

func renderGetMediaServiceCapabilities() string {
	return wrapSOAP(`<trt:GetServiceCapabilitiesResponse>` +
		`<trt:Capabilities SnapshotUri="true" Rotation="false" VideoSourceMode="false" OSD="false">` +
		`<trt:ProfileCapabilities MaximumNumberOfProfiles="2"/>` +
		`<trt:StreamingCapabilities RTPMulticast="false" RTP_TCP="true" RTP_RTSP_TCP="true"/>` +
		`</trt:Capabilities></trt:GetServiceCapabilitiesResponse>`)
}

func renderGetScopes(id CameraIdentity) string {
	var b strings.Builder
	b.WriteString(`<tds:GetScopesResponse>`)
	for _, s := range id.scopes() {
		b.WriteString(fmt.Sprintf(
			`<tds:Scopes><tt:ScopeDef>Fixed</tt:ScopeDef><tt:ScopeItem>%s</tt:ScopeItem></tds:Scopes>`,
			xmlEsc(s),
		))
	}
	b.WriteString(`</tds:GetScopesResponse>`)
	return wrapSOAP(b.String())
}

func renderGetNetworkInterfaces(id CameraIdentity) string {
	return wrapSOAP(fmt.Sprintf(
		`<tds:GetNetworkInterfacesResponse><tds:NetworkInterfaces token="eth0">`+
			`<tt:Enabled>true</tt:Enabled>`+
			`<tt:Info><tt:Name>eth0</tt:Name><tt:HwAddress>%s</tt:HwAddress><tt:MTU>1500</tt:MTU></tt:Info>`+
			`<tt:Link><tt:AdminSettings><tt:AutoNegotiation>true</tt:AutoNegotiation><tt:Speed>1000</tt:Speed><tt:Duplex>Full</tt:Duplex></tt:AdminSettings>`+
			`<tt:OperSettings><tt:AutoNegotiation>true</tt:AutoNegotiation><tt:Speed>1000</tt:Speed><tt:Duplex>Full</tt:Duplex></tt:OperSettings>`+
			`<tt:InterfaceType>0</tt:InterfaceType></tt:Link>`+
			`<tt:IPv4><tt:Enabled>true</tt:Enabled><tt:Config>`+
			`<tt:Manual><tt:Address>%s</tt:Address><tt:PrefixLength>24</tt:PrefixLength></tt:Manual>`+
			`<tt:DHCP>false</tt:DHCP></tt:Config></tt:IPv4>`+
			`</tds:NetworkInterfaces></tds:GetNetworkInterfacesResponse>`,
		xmlEsc(strings.ToLower(id.Channel.MAC)),
		xmlEsc(id.AdvertiseIP),
	))
}

func renderGetNetworkProtocols(id CameraIdentity) string {
	return wrapSOAP(fmt.Sprintf(
		`<tds:GetNetworkProtocolsResponse>`+
			`<tds:NetworkProtocols><tt:Name>HTTP</tt:Name><tt:Enabled>true</tt:Enabled><tt:Port>%d</tt:Port></tds:NetworkProtocols>`+
			`<tds:NetworkProtocols><tt:Name>RTSP</tt:Name><tt:Enabled>true</tt:Enabled><tt:Port>%d</tt:Port></tds:NetworkProtocols>`+
			`</tds:GetNetworkProtocolsResponse>`,
		id.Channel.ONVIFPort,
		id.Channel.RTSPPort,
	))
}

func renderGetHostname(id CameraIdentity) string {
	host := fmt.Sprintf("ds7216-ch%02d", id.Channel.ID)
	return wrapSOAP(fmt.Sprintf(
		`<tds:GetHostnameResponse><tds:HostnameInformation>`+
			`<tt:FromDHCP>false</tt:FromDHCP><tt:Name>%s</tt:Name>`+
			`</tds:HostnameInformation></tds:GetHostnameResponse>`,
		xmlEsc(host),
	))
}

func renderGetDNS() string {
	return wrapSOAP(`<tds:GetDNSResponse><tds:DNSInformation><tt:FromDHCP>true</tt:FromDHCP></tds:DNSInformation></tds:GetDNSResponse>`)
}

func renderGetNTP() string {
	return wrapSOAP(`<tds:GetNTPResponse><tds:NTPInformation><tt:FromDHCP>false</tt:FromDHCP></tds:NTPInformation></tds:GetNTPResponse>`)
}

func renderGetDiscoveryMode() string {
	return wrapSOAP(`<tds:GetDiscoveryModeResponse><tds:DiscoveryMode>Discoverable</tds:DiscoveryMode></tds:GetDiscoveryModeResponse>`)
}

func renderGetUsers(username string) string {
	if username == "" {
		username = "admin"
	}
	return wrapSOAP(fmt.Sprintf(
		`<tds:GetUsersResponse><tds:User><tt:Username>%s</tt:Username><tt:UserLevel>Administrator</tt:UserLevel></tds:User></tds:GetUsersResponse>`,
		xmlEsc(username),
	))
}

func renderVideoSourceXML(id CameraIdentity) string {
	return fmt.Sprintf(
		`<tt:Framerate>%d</tt:Framerate><tt:Resolution><tt:Width>%d</tt:Width><tt:Height>%d</tt:Height></tt:Resolution>`,
		id.Channel.MainStream.FPS,
		id.Channel.MainStream.Width,
		id.Channel.MainStream.Height,
	)
}

func renderGetVideoSources(id CameraIdentity) string {
	return wrapSOAP(fmt.Sprintf(
		`<trt:GetVideoSourcesResponse><trt:VideoSources token="%s">%s</trt:VideoSources></trt:GetVideoSourcesResponse>`,
		xmlEsc(id.videoSourceToken()),
		renderVideoSourceXML(id),
	))
}

func renderVideoSourceConfigInner(id CameraIdentity) string {
	return fmt.Sprintf(
		`<tt:Name>VideoSourceConfig_%d</tt:Name><tt:UseCount>2</tt:UseCount>`+
			`<tt:SourceToken>%s</tt:SourceToken>`+
			`<tt:Bounds x="0" y="0" width="%d" height="%d"/>`,
		id.Channel.ID,
		xmlEsc(id.videoSourceToken()),
		id.Channel.MainStream.Width,
		id.Channel.MainStream.Height,
	)
}

func renderGetVideoSourceConfigurations(id CameraIdentity) string {
	return wrapSOAP(fmt.Sprintf(
		`<trt:GetVideoSourceConfigurationsResponse>`+
			`<trt:Configurations token="%s">%s</trt:Configurations>`+
			`</trt:GetVideoSourceConfigurationsResponse>`,
		xmlEsc(id.videoSourceCfgToken()),
		renderVideoSourceConfigInner(id),
	))
}

func renderVideoEncoderConfigInner(name string, s config.StreamProfileConfig) string {
	// ONVIF Media v1 schema only defines H264, MPEG4, JPEG.
	enc := "H264"
	if strings.EqualFold(s.Codec, "JPEG") || strings.EqualFold(s.Codec, "MJPEG") {
		enc = "JPEG"
	}
	govLen := s.FPS * 2
	if govLen <= 0 {
		govLen = 30
	}
	return fmt.Sprintf(
		`<tt:Name>%s</tt:Name><tt:UseCount>1</tt:UseCount>`+
			`<tt:Encoding>%s</tt:Encoding>`+
			`<tt:Resolution><tt:Width>%d</tt:Width><tt:Height>%d</tt:Height></tt:Resolution>`+
			`<tt:Quality>%d</tt:Quality>`+
			`<tt:RateControl><tt:FrameRateLimit>%d</tt:FrameRateLimit><tt:EncodingInterval>1</tt:EncodingInterval><tt:BitrateLimit>%d</tt:BitrateLimit></tt:RateControl>`+
			`<tt:H264><tt:GovLength>%d</tt:GovLength><tt:H264Profile>Main</tt:H264Profile></tt:H264>`+
			`<tt:Multicast><tt:Address><tt:Type>IPv4</tt:Type><tt:IPv4Address>0.0.0.0</tt:IPv4Address></tt:Address><tt:Port>0</tt:Port><tt:TTL>0</tt:TTL><tt:AutoStart>false</tt:AutoStart></tt:Multicast>`+
			`<tt:SessionTimeout>PT60S</tt:SessionTimeout>`,
		xmlEsc(name),
		enc,
		s.Width, s.Height,
		s.Quality,
		s.FPS, s.Bitrate,
		govLen,
	)
}

func renderProfileElement(tag string, id CameraIdentity, token, name, encToken string, s config.StreamProfileConfig) string {
	return fmt.Sprintf(
		`<%s token="%s" fixed="true">`+
			`<tt:Name>%s</tt:Name>`+
			`<tt:VideoSourceConfiguration token="%s">%s</tt:VideoSourceConfiguration>`+
			`<tt:VideoEncoderConfiguration token="%s">%s</tt:VideoEncoderConfiguration>`+
			`</%s>`,
		tag, xmlEsc(token),
		xmlEsc(name),
		xmlEsc(id.videoSourceCfgToken()), renderVideoSourceConfigInner(id),
		xmlEsc(encToken), renderVideoEncoderConfigInner(encToken, s),
		tag,
	)
}

func renderGetProfiles(id CameraIdentity) string {
	var b strings.Builder
	b.WriteString(`<trt:GetProfilesResponse>`)
	b.WriteString(renderProfileElement("trt:Profiles", id, ProfileMainToken, "MainStream", "VideoEncoder_Main", id.Channel.MainStream))
	if id.Channel.SubStream != nil {
		b.WriteString(renderProfileElement("trt:Profiles", id, ProfileSubToken, "SubStream", "VideoEncoder_Sub", *id.Channel.SubStream))
	}
	b.WriteString(`</trt:GetProfilesResponse>`)
	return wrapSOAP(b.String())
}

func renderGetProfile(id CameraIdentity, token string) string {
	if token == ProfileSubToken && id.Channel.SubStream != nil {
		return wrapSOAP(`<trt:GetProfileResponse>` +
			renderProfileElement("trt:Profile", id, ProfileSubToken, "SubStream", "VideoEncoder_Sub", *id.Channel.SubStream) +
			`</trt:GetProfileResponse>`)
	}
	return wrapSOAP(`<trt:GetProfileResponse>` +
		renderProfileElement("trt:Profile", id, ProfileMainToken, "MainStream", "VideoEncoder_Main", id.Channel.MainStream) +
		`</trt:GetProfileResponse>`)
}

func renderGetVideoEncoderConfigurations(id CameraIdentity) string {
	var b strings.Builder
	b.WriteString(`<trt:GetVideoEncoderConfigurationsResponse>`)
	b.WriteString(fmt.Sprintf(`<trt:Configurations token="VideoEncoder_Main">%s</trt:Configurations>`,
		renderVideoEncoderConfigInner("VideoEncoder_Main", id.Channel.MainStream)))
	if id.Channel.SubStream != nil {
		b.WriteString(fmt.Sprintf(`<trt:Configurations token="VideoEncoder_Sub">%s</trt:Configurations>`,
			renderVideoEncoderConfigInner("VideoEncoder_Sub", *id.Channel.SubStream)))
	}
	b.WriteString(`</trt:GetVideoEncoderConfigurationsResponse>`)
	return wrapSOAP(b.String())
}

func renderGetVideoEncoderConfiguration(id CameraIdentity, token string) string {
	if token == "VideoEncoder_Sub" && id.Channel.SubStream != nil {
		return wrapSOAP(fmt.Sprintf(`<trt:GetVideoEncoderConfigurationResponse><trt:Configuration token="VideoEncoder_Sub">%s</trt:Configuration></trt:GetVideoEncoderConfigurationResponse>`,
			renderVideoEncoderConfigInner("VideoEncoder_Sub", *id.Channel.SubStream)))
	}
	return wrapSOAP(fmt.Sprintf(`<trt:GetVideoEncoderConfigurationResponse><trt:Configuration token="VideoEncoder_Main">%s</trt:Configuration></trt:GetVideoEncoderConfigurationResponse>`,
		renderVideoEncoderConfigInner("VideoEncoder_Main", id.Channel.MainStream)))
}

func renderGetVideoEncoderConfigurationOptions(id CameraIdentity, profileOrCfgToken string) string {
	s := id.Channel.MainStream
	if (profileOrCfgToken == ProfileSubToken || profileOrCfgToken == "VideoEncoder_Sub") && id.Channel.SubStream != nil {
		s = *id.Channel.SubStream
	}
	return wrapSOAP(fmt.Sprintf(
		`<trt:GetVideoEncoderConfigurationOptionsResponse><trt:Options>`+
			`<tt:QualityRange><tt:Min>1</tt:Min><tt:Max>6</tt:Max></tt:QualityRange>`+
			`<tt:H264>`+
			`<tt:ResolutionsAvailable><tt:Width>%d</tt:Width><tt:Height>%d</tt:Height></tt:ResolutionsAvailable>`+
			`<tt:GovLengthRange><tt:Min>1</tt:Min><tt:Max>120</tt:Max></tt:GovLengthRange>`+
			`<tt:FrameRateRange><tt:Min>1</tt:Min><tt:Max>%d</tt:Max></tt:FrameRateRange>`+
			`<tt:EncodingIntervalRange><tt:Min>1</tt:Min><tt:Max>1</tt:Max></tt:EncodingIntervalRange>`+
			`<tt:H264ProfilesSupported>Baseline</tt:H264ProfilesSupported>`+
			`<tt:H264ProfilesSupported>Main</tt:H264ProfilesSupported>`+
			`<tt:H264ProfilesSupported>High</tt:H264ProfilesSupported>`+
			`</tt:H264>`+
			`</trt:Options></trt:GetVideoEncoderConfigurationOptionsResponse>`,
		s.Width, s.Height, s.FPS,
	))
}

func renderGetStreamUri(id CameraIdentity, profileToken string) string {
	return wrapSOAP(fmt.Sprintf(
		`<trt:GetStreamUriResponse><trt:MediaUri>`+
			`<tt:Uri>%s</tt:Uri>`+
			`<tt:InvalidAfterConnect>false</tt:InvalidAfterConnect>`+
			`<tt:InvalidAfterReboot>false</tt:InvalidAfterReboot>`+
			`<tt:Timeout>PT60S</tt:Timeout>`+
			`</trt:MediaUri></trt:GetStreamUriResponse>`,
		xmlEsc(id.streamURI(profileToken)),
	))
}

func renderGetSnapshotUri(id CameraIdentity, profileToken string) string {
	return wrapSOAP(fmt.Sprintf(
		`<trt:GetSnapshotUriResponse><trt:MediaUri>`+
			`<tt:Uri>%s</tt:Uri>`+
			`<tt:InvalidAfterConnect>false</tt:InvalidAfterConnect>`+
			`<tt:InvalidAfterReboot>false</tt:InvalidAfterReboot>`+
			`<tt:Timeout>PT60S</tt:Timeout>`+
			`</trt:MediaUri></trt:GetSnapshotUriResponse>`,
		xmlEsc(id.snapshotURI(profileToken)),
	))
}

func renderGetEventServiceCapabilities() string {
	return wrapSOAP(`<tev:GetServiceCapabilitiesResponse>` +
		`<tev:Capabilities WSSubscriptionPolicySupport="false" WSPullPointSupport="true" ` +
		`WSPausableSubscriptionManagerInterfaceSupport="false" MaxNotificationProducers="4" MaxPullPoints="32" PersistentNotificationStorage="false"/>` +
		`</tev:GetServiceCapabilitiesResponse>`)
}

func renderGetEventProperties() string {
	return wrapSOAP(`<tev:GetEventPropertiesResponse>` +
		`<tev:TopicNamespaceLocation>http://www.onvif.org/onvif/ver10/topics/topicns.xml</tev:TopicNamespaceLocation>` +
		`<wsnt:FixedTopicSet>true</wsnt:FixedTopicSet>` +
		`<wstop:TopicSet xmlns:wstop="http://docs.oasis-open.org/wsn/t-1">` +
		`<tns1:RuleEngine><CellMotionDetector><Motion wstop:topic="true">` +
		`<tt:MessageDescription IsProperty="true">` +
		`<tt:Source><tt:SimpleItemDescription Name="VideoSourceConfigurationToken" Type="tt:ReferenceToken"/></tt:Source>` +
		`<tt:Data><tt:SimpleItemDescription Name="IsMotion" Type="xsd:boolean"/></tt:Data>` +
		`</tt:MessageDescription></Motion></CellMotionDetector></tns1:RuleEngine>` +
		`</wstop:TopicSet>` +
		`<wsnt:TopicExpressionDialect>http://www.onvif.org/ver10/tev/topicExpression/ConcreteSet</wsnt:TopicExpressionDialect>` +
		`<tev:MessageContentFilterDialect>http://www.onvif.org/ver10/tev/messageContentFilter/ItemFilter</tev:MessageContentFilterDialect>` +
		`</tev:GetEventPropertiesResponse>`)
}

func renderCreatePullPointSubscription(subURL string, now, term time.Time) string {
	return wrapSOAP(fmt.Sprintf(
		`<tev:CreatePullPointSubscriptionResponse>`+
			`<tev:SubscriptionReference><wsa:Address>%s</wsa:Address></tev:SubscriptionReference>`+
			`<wsnt:CurrentTime>%s</wsnt:CurrentTime>`+
			`<wsnt:TerminationTime>%s</wsnt:TerminationTime>`+
			`</tev:CreatePullPointSubscriptionResponse>`,
		xmlEsc(subURL),
		now.UTC().Format(time.RFC3339),
		term.UTC().Format(time.RFC3339),
	))
}

func renderPullMessages(videoSourceCfgToken string, msgs []MotionNotification, now, term time.Time) string {
	var b strings.Builder
	b.WriteString(fmt.Sprintf(
		`<tev:PullMessagesResponse><tev:CurrentTime>%s</tev:CurrentTime><tev:TerminationTime>%s</tev:TerminationTime>`,
		now.UTC().Format(time.RFC3339),
		term.UTC().Format(time.RFC3339),
	))
	for _, m := range msgs {
		isMotion := "false"
		if m.Active {
			isMotion = "true"
		}
		op := m.Operation
		if op == "" {
			op = "Changed"
		}
		b.WriteString(fmt.Sprintf(
			`<wsnt:NotificationMessage>`+
				`<wsnt:Topic Dialect="http://www.onvif.org/ver10/tev/topicExpression/ConcreteSet">tns1:RuleEngine/CellMotionDetector/Motion</wsnt:Topic>`+
				`<wsnt:Message><tt:Message UtcTime="%s" PropertyOperation="%s">`+
				`<tt:Source><tt:SimpleItem Name="VideoSourceConfigurationToken" Value="%s"/></tt:Source>`+
				`<tt:Data><tt:SimpleItem Name="IsMotion" Value="%s"/></tt:Data>`+
				`</tt:Message></wsnt:Message></wsnt:NotificationMessage>`,
			m.Timestamp.UTC().Format(time.RFC3339),
			xmlEsc(op),
			xmlEsc(videoSourceCfgToken),
			isMotion,
		))
	}
	b.WriteString(`</tev:PullMessagesResponse>`)
	return wrapSOAP(b.String())
}

func renderRenew(now, term time.Time) string {
	return wrapSOAP(fmt.Sprintf(
		`<wsnt:RenewResponse><wsnt:TerminationTime>%s</wsnt:TerminationTime><wsnt:CurrentTime>%s</wsnt:CurrentTime></wsnt:RenewResponse>`,
		term.UTC().Format(time.RFC3339),
		now.UTC().Format(time.RFC3339),
	))
}
