package upnp

import (
	"bytes"
	"encoding/xml"
	"fmt"
	"io"
	"strings"
)

const (
	DeviceTypeMediaRenderer  = "urn:schemas-upnp-org:device:MediaRenderer:1"
	ServiceAVTransport       = "urn:schemas-upnp-org:service:AVTransport:1"
	ServiceRenderingControl  = "urn:schemas-upnp-org:service:RenderingControl:1"
	ServiceConnectionManager = "urn:schemas-upnp-org:service:ConnectionManager:1"
	ServiceSDMLink           = "urn:sdm-lab:service:SDMLink:1"
)

// SupportedSinkProtocols lists MIME types advertised to UPnP/DLNA controllers.
var SupportedSinkProtocols = strings.Join([]string{
	"http-get:*:audio/x-dff:*",
	"http-get:*:audio/dff:*",
	"http-get:*:audio/x-dsf:*",
	"http-get:*:audio/dsf:*",
	"http-get:*:audio/dsd:*",
	"http-get:*:audio/x-dsd:*",
	"http-get:*:audio/wav:*",
	"http-get:*:audio/x-wav:*",
	"http-get:*:audio/L16:*",
	"http-get:*:audio/L24:*",
	"http-get:*:audio/flac:*",
	"http-get:*:audio/x-flac:*",
	"http-get:*:audio/aiff:*",
	"http-get:*:audio/x-aiff:*",
	"http-get:*:audio/mpeg:*",
	"http-get:*:audio/mp4:*",
	"http-get:*:audio/aac:*",
	"http-get:*:audio/ogg:*",
	"http-get:*:application/octet-stream:*",
	"http-get:*:*:*",
	"sdmlink-udp:*:audio/x-sdmlink:SDM-Link=v1;MTU=1360",
	"sdmlink-tcp:*:audio/x-sdmlink:SDM-Link=v1",
}, ",")

type scpdDoc struct {
	XMLName     xml.Name        `xml:"urn:schemas-upnp-org:service-1-0 scpd"`
	SpecVersion specVer         `xml:"specVersion"`
	ActionList  []scpdAction    `xml:"actionList>action"`
	StateTable  []scpdStateVar  `xml:"serviceStateTable>stateVariable"`
}

type specVer struct {
	Major int `xml:"major"`
	Minor int `xml:"minor"`
}

type scpdAction struct {
	Name string        `xml:"name"`
	Args []scpdArg     `xml:"argumentList>argument,omitempty"`
}

type scpdArg struct {
	Name      string `xml:"name"`
	Direction string `xml:"direction"`
	Related   string `xml:"relatedStateVariable"`
}

type scpdValueRange struct {
	Minimum int `xml:"minimum"`
	Maximum int `xml:"maximum"`
	Step    int `xml:"step"`
}

type scpdStateVar struct {
	SendEvents string          `xml:"sendEvents,attr"`
	Name       string          `xml:"name"`
	DataType   string          `xml:"dataType"`
	Allowed    []string        `xml:"allowedValueList>allowedValue,omitempty"`
	Range      *scpdValueRange `xml:"allowedValueRange,omitempty"`
}

func inArg(name, related string) scpdArg {
	return scpdArg{Name: name, Direction: "in", Related: related}
}

func outArg(name, related string) scpdArg {
	return scpdArg{Name: name, Direction: "out", Related: related}
}

func marshalXMLDoc(v any) []byte {
	out, err := xml.MarshalIndent(v, "", "  ")
	if err != nil {
		panic(err)
	}
	return append([]byte(xml.Header), out...)
}

func buildDeviceDescription(cfg Config, presentationURL string) []byte {
	type dlnaDoc struct {
		XMLName xml.Name `xml:"urn:schemas-dlna-org:device-1-0 X_DLNADOC"`
		Value   string   `xml:",chardata"`
	}
	type sdmLinkDoc struct {
		XMLName   xml.Name `xml:"urn:sdm-lab:sdmlink-1-0 X_SDMLINK"`
		Version   int      `xml:"version,attr"`
		Port      int      `xml:"port,attr"`
		UDPPort   int      `xml:"udpPort,attr"`
		Transport string   `xml:"transport,attr"`
		MTU       int      `xml:"mtu,attr"`
		DSD       int      `xml:"dsd,attr"`
		PCM       int      `xml:"pcm,attr"`
		Value     string   `xml:",chardata"`
	}
	type serviceEntry struct {
		ServiceType string `xml:"serviceType"`
		ServiceID   string `xml:"serviceId"`
		SCPDURL     string `xml:"SCPDURL"`
		ControlURL  string `xml:"controlURL"`
		EventSubURL string `xml:"eventSubURL"`
	}
	type deviceEntry struct {
		DeviceType       string         `xml:"deviceType"`
		FriendlyName     string         `xml:"friendlyName"`
		Manufacturer     string         `xml:"manufacturer"`
		ManufacturerURL  string         `xml:"manufacturerURL,omitempty"`
		ModelDescription string         `xml:"modelDescription,omitempty"`
		ModelName        string         `xml:"modelName"`
		ModelNumber      string         `xml:"modelNumber"`
		SerialNumber     string         `xml:"serialNumber,omitempty"`
		UDN              string         `xml:"UDN"`
		DLNADoc          dlnaDoc        `xml:"X_DLNADOC"`
		SDMLinkDoc       *sdmLinkDoc    `xml:",omitempty"`
		Services         []serviceEntry `xml:"serviceList>service"`
		PresentationURL  string         `xml:"presentationURL,omitempty"`
	}
	type rootDoc struct {
		XMLName     xml.Name    `xml:"urn:schemas-upnp-org:device-1-0 root"`
		SpecVersion specVer     `xml:"specVersion"`
		Device      deviceEntry `xml:"device"`
	}

	serial := strings.TrimPrefix(cfg.UDN, "uuid:")
	if len(serial) > 12 {
		serial = serial[:12]
	}

	var sdmNode *sdmLinkDoc
	if hdrVal := cfg.SDMLink.HeaderValue(); hdrVal != "" {
		udpPort := cfg.SDMLink.UDPPort
		if udpPort <= 0 {
			udpPort = cfg.SDMLink.Port
		}
		mtu := cfg.SDMLink.MTU
		if mtu <= 0 {
			mtu = 1360
		}
		maxPCM := cfg.SDMLink.MaxPCM
		if maxPCM <= 0 {
			maxPCM = 768000
		}
		sdmNode = &sdmLinkDoc{
			Version:   1,
			Port:      cfg.SDMLink.Port,
			UDPPort:   udpPort,
			Transport: "udp-iso,tcp",
			MTU:       mtu,
			DSD:       cfg.SDMLink.MaxDSD,
			PCM:       maxPCM,
			Value:     hdrVal,
		}
	}

	doc := rootDoc{
		SpecVersion: specVer{Major: 1, Minor: 0},
		Device: deviceEntry{
			DeviceType:       DeviceTypeMediaRenderer,
			FriendlyName:     cfg.FriendlyName,
			Manufacturer:     cfg.Manufacturer,
			ModelDescription: "Bit-Perfect Direct ALSA DSD512 / PCM Network Audio Transport",
			ModelName:        cfg.ModelName,
			ModelNumber:      "1.0",
			SerialNumber:     serial,
			UDN:              cfg.UDN,
			DLNADoc:          dlnaDoc{Value: "DMR-1.50"},
			SDMLinkDoc:       sdmNode,
			PresentationURL:  presentationURL,
			Services: []serviceEntry{
				{
					ServiceType: ServiceAVTransport,
					ServiceID:   "urn:upnp-org:serviceId:AVTransport",
					SCPDURL:     "/upnp/scpd/AVTransport.xml",
					ControlURL:  "/upnp/ctl/AVTransport",
					EventSubURL: "/upnp/evt/AVTransport",
				},
				{
					ServiceType: ServiceRenderingControl,
					ServiceID:   "urn:upnp-org:serviceId:RenderingControl",
					SCPDURL:     "/upnp/scpd/RenderingControl.xml",
					ControlURL:  "/upnp/ctl/RenderingControl",
					EventSubURL: "/upnp/evt/RenderingControl",
				},
				{
					ServiceType: ServiceConnectionManager,
					ServiceID:   "urn:upnp-org:serviceId:ConnectionManager",
					SCPDURL:     "/upnp/scpd/ConnectionManager.xml",
					ControlURL:  "/upnp/ctl/ConnectionManager",
					EventSubURL: "/upnp/evt/ConnectionManager",
				},
			},
		},
	}
	return marshalXMLDoc(doc)
}

func buildAVTransportSCPD() []byte {
	doc := scpdDoc{
		SpecVersion: specVer{Major: 1, Minor: 0},
		ActionList: []scpdAction{
			{Name: "SetAVTransportURI", Args: []scpdArg{
				inArg("InstanceID", "A_ARG_TYPE_InstanceID"),
				inArg("CurrentURI", "AVTransportURI"),
				inArg("CurrentURIMetaData", "AVTransportURIMetaData"),
			}},
			{Name: "SetNextAVTransportURI", Args: []scpdArg{
				inArg("InstanceID", "A_ARG_TYPE_InstanceID"),
				inArg("NextURI", "NextAVTransportURI"),
				inArg("NextURIMetaData", "NextAVTransportURIMetaData"),
			}},
			{Name: "Play", Args: []scpdArg{
				inArg("InstanceID", "A_ARG_TYPE_InstanceID"),
				inArg("Speed", "TransportPlaySpeed"),
			}},
			{Name: "Stop", Args: []scpdArg{
				inArg("InstanceID", "A_ARG_TYPE_InstanceID"),
			}},
			{Name: "Pause", Args: []scpdArg{
				inArg("InstanceID", "A_ARG_TYPE_InstanceID"),
			}},
			{Name: "Seek", Args: []scpdArg{
				inArg("InstanceID", "A_ARG_TYPE_InstanceID"),
				inArg("Unit", "A_ARG_TYPE_SeekMode"),
				inArg("Target", "A_ARG_TYPE_SeekTarget"),
			}},
			{Name: "GetTransportInfo", Args: []scpdArg{
				inArg("InstanceID", "A_ARG_TYPE_InstanceID"),
				outArg("CurrentTransportState", "TransportState"),
				outArg("CurrentTransportStatus", "TransportStatus"),
				outArg("CurrentSpeed", "TransportPlaySpeed"),
			}},
			{Name: "GetPositionInfo", Args: []scpdArg{
				inArg("InstanceID", "A_ARG_TYPE_InstanceID"),
				outArg("Track", "CurrentTrack"),
				outArg("TrackDuration", "CurrentTrackDuration"),
				outArg("TrackMetaData", "CurrentTrackMetaData"),
				outArg("TrackURI", "CurrentTrackURI"),
				outArg("RelTime", "RelativeTimePosition"),
				outArg("AbsTime", "AbsoluteTimePosition"),
				outArg("RelCount", "RelativeCounterPosition"),
				outArg("AbsCount", "AbsoluteCounterPosition"),
			}},
			{Name: "GetMediaInfo", Args: []scpdArg{
				inArg("InstanceID", "A_ARG_TYPE_InstanceID"),
				outArg("NrTracks", "NumberOfTracks"),
				outArg("MediaDuration", "CurrentMediaDuration"),
				outArg("CurrentURI", "AVTransportURI"),
				outArg("CurrentURIMetaData", "AVTransportURIMetaData"),
				outArg("NextURI", "NextAVTransportURI"),
				outArg("NextURIMetaData", "NextAVTransportURIMetaData"),
				outArg("PlayMedium", "PlaybackStorageMedium"),
				outArg("RecordMedium", "RecordStorageMedium"),
				outArg("WriteStatus", "RecordMediumWriteStatus"),
			}},
			{Name: "GetDeviceCapabilities", Args: []scpdArg{
				inArg("InstanceID", "A_ARG_TYPE_InstanceID"),
				outArg("PlayMedia", "PossiblePlaybackStorageMedia"),
				outArg("RecMedia", "PossibleRecordStorageMedia"),
				outArg("RecQualityModes", "PossibleRecordQualityModes"),
			}},
			{Name: "GetTransportSettings", Args: []scpdArg{
				inArg("InstanceID", "A_ARG_TYPE_InstanceID"),
				outArg("PlayMode", "CurrentPlayMode"),
				outArg("RecQualityMode", "CurrentRecordQualityMode"),
			}},
			{Name: "GetCurrentTransportActions", Args: []scpdArg{
				inArg("InstanceID", "A_ARG_TYPE_InstanceID"),
				outArg("Actions", "CurrentTransportActions"),
			}},
		},
		StateTable: []scpdStateVar{
			{SendEvents: "yes", Name: "LastChange", DataType: "string"},
			{SendEvents: "no", Name: "TransportState", DataType: "string", Allowed: []string{"STOPPED", "PLAYING", "TRANSITIONING", "PAUSED_PLAYBACK", "NO_MEDIA_PRESENT"}},
			{SendEvents: "no", Name: "TransportStatus", DataType: "string", Allowed: []string{"OK", "ERROR_OCCURRED"}},
			{SendEvents: "no", Name: "TransportPlaySpeed", DataType: "string", Allowed: []string{"1"}},
			{SendEvents: "no", Name: "CurrentPlayMode", DataType: "string", Allowed: []string{"NORMAL"}},
			{SendEvents: "no", Name: "CurrentRecordQualityMode", DataType: "string"},
			{SendEvents: "no", Name: "PossiblePlaybackStorageMedia", DataType: "string"},
			{SendEvents: "no", Name: "PossibleRecordStorageMedia", DataType: "string"},
			{SendEvents: "no", Name: "PossibleRecordQualityModes", DataType: "string"},
			{SendEvents: "no", Name: "NumberOfTracks", DataType: "ui4"},
			{SendEvents: "no", Name: "CurrentTrack", DataType: "ui4"},
			{SendEvents: "no", Name: "CurrentTrackDuration", DataType: "string"},
			{SendEvents: "no", Name: "CurrentMediaDuration", DataType: "string"},
			{SendEvents: "no", Name: "CurrentTrackMetaData", DataType: "string"},
			{SendEvents: "no", Name: "CurrentTrackURI", DataType: "string"},
			{SendEvents: "no", Name: "AVTransportURI", DataType: "string"},
			{SendEvents: "no", Name: "AVTransportURIMetaData", DataType: "string"},
			{SendEvents: "no", Name: "NextAVTransportURI", DataType: "string"},
			{SendEvents: "no", Name: "NextAVTransportURIMetaData", DataType: "string"},
			{SendEvents: "no", Name: "PlaybackStorageMedium", DataType: "string"},
			{SendEvents: "no", Name: "RecordStorageMedium", DataType: "string"},
			{SendEvents: "no", Name: "RecordMediumWriteStatus", DataType: "string"},
			{SendEvents: "no", Name: "RelativeTimePosition", DataType: "string"},
			{SendEvents: "no", Name: "AbsoluteTimePosition", DataType: "string"},
			{SendEvents: "no", Name: "RelativeCounterPosition", DataType: "i4"},
			{SendEvents: "no", Name: "AbsoluteCounterPosition", DataType: "i4"},
			{SendEvents: "no", Name: "CurrentTransportActions", DataType: "string"},
			{SendEvents: "no", Name: "A_ARG_TYPE_InstanceID", DataType: "ui4"},
			{SendEvents: "no", Name: "A_ARG_TYPE_SeekMode", DataType: "string", Allowed: []string{"REL_TIME", "ABS_TIME"}},
			{SendEvents: "no", Name: "A_ARG_TYPE_SeekTarget", DataType: "string"},
		},
	}
	return marshalXMLDoc(doc)
}

func buildRenderingControlSCPD() []byte {
	doc := scpdDoc{
		SpecVersion: specVer{Major: 1, Minor: 0},
		ActionList: []scpdAction{
			{Name: "GetMute", Args: []scpdArg{
				inArg("InstanceID", "A_ARG_TYPE_InstanceID"),
				inArg("Channel", "A_ARG_TYPE_Channel"),
				outArg("CurrentMute", "Mute"),
			}},
			{Name: "SetMute", Args: []scpdArg{
				inArg("InstanceID", "A_ARG_TYPE_InstanceID"),
				inArg("Channel", "A_ARG_TYPE_Channel"),
				inArg("DesiredMute", "Mute"),
			}},
			{Name: "GetVolume", Args: []scpdArg{
				inArg("InstanceID", "A_ARG_TYPE_InstanceID"),
				inArg("Channel", "A_ARG_TYPE_Channel"),
				outArg("CurrentVolume", "Volume"),
			}},
			{Name: "SetVolume", Args: []scpdArg{
				inArg("InstanceID", "A_ARG_TYPE_InstanceID"),
				inArg("Channel", "A_ARG_TYPE_Channel"),
				inArg("DesiredVolume", "Volume"),
			}},
		},
		StateTable: []scpdStateVar{
			{SendEvents: "yes", Name: "LastChange", DataType: "string"},
			{SendEvents: "no", Name: "Mute", DataType: "boolean"},
			{SendEvents: "no", Name: "Volume", DataType: "ui2", Range: &scpdValueRange{Minimum: 0, Maximum: 100, Step: 1}},
			{SendEvents: "no", Name: "A_ARG_TYPE_InstanceID", DataType: "ui4"},
			{SendEvents: "no", Name: "A_ARG_TYPE_Channel", DataType: "string", Allowed: []string{"Master"}},
		},
	}
	return marshalXMLDoc(doc)
}

func buildConnectionManagerSCPD() []byte {
	doc := scpdDoc{
		SpecVersion: specVer{Major: 1, Minor: 0},
		ActionList: []scpdAction{
			{Name: "GetProtocolInfo", Args: []scpdArg{
				outArg("Source", "SourceProtocolInfo"),
				outArg("Sink", "SinkProtocolInfo"),
			}},
			{Name: "GetCurrentConnectionIDs", Args: []scpdArg{
				outArg("ConnectionIDs", "CurrentConnectionIDs"),
			}},
			{Name: "GetCurrentConnectionInfo", Args: []scpdArg{
				inArg("ConnectionID", "A_ARG_TYPE_ConnectionID"),
				outArg("RcsID", "A_ARG_TYPE_RcsID"),
				outArg("AVTransportID", "A_ARG_TYPE_AVTransportID"),
				outArg("ProtocolInfo", "A_ARG_TYPE_ProtocolInfo"),
				outArg("PeerConnectionManager", "A_ARG_TYPE_ConnectionManager"),
				outArg("PeerConnectionID", "A_ARG_TYPE_ConnectionID"),
				outArg("Direction", "A_ARG_TYPE_Direction"),
				outArg("Status", "A_ARG_TYPE_ConnectionStatus"),
			}},
		},
		StateTable: []scpdStateVar{
			{SendEvents: "yes", Name: "SourceProtocolInfo", DataType: "string"},
			{SendEvents: "yes", Name: "SinkProtocolInfo", DataType: "string"},
			{SendEvents: "yes", Name: "CurrentConnectionIDs", DataType: "string"},
			{SendEvents: "no", Name: "A_ARG_TYPE_ConnectionStatus", DataType: "string"},
			{SendEvents: "no", Name: "A_ARG_TYPE_ConnectionManager", DataType: "string"},
			{SendEvents: "no", Name: "A_ARG_TYPE_Direction", DataType: "string"},
			{SendEvents: "no", Name: "A_ARG_TYPE_ProtocolInfo", DataType: "string"},
			{SendEvents: "no", Name: "A_ARG_TYPE_ConnectionID", DataType: "i4"},
			{SendEvents: "no", Name: "A_ARG_TYPE_AVTransportID", DataType: "i4"},
			{SendEvents: "no", Name: "A_ARG_TYPE_RcsID", DataType: "i4"},
		},
	}
	return marshalXMLDoc(doc)
}

// soapParam represents one output XML element inside a SOAP ActionResponse.
type soapParam struct {
	Name  string
	Value string
}

func buildSOAPResponse(serviceType, action string, params ...soapParam) []byte {
	var b bytes.Buffer
	b.WriteString(xml.Header)
	fmt.Fprintf(&b, `<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/" s:encodingStyle="http://schemas.xmlsoap.org/soap/encoding/"><s:Body><u:%sResponse xmlns:u="%s">`, action, serviceType)
	for _, p := range params {
		fmt.Fprintf(&b, "<%s>", p.Name)
		_ = xml.EscapeText(&b, []byte(p.Value))
		fmt.Fprintf(&b, "</%s>", p.Name)
	}
	fmt.Fprintf(&b, `</u:%sResponse></s:Body></s:Envelope>`, action)
	return b.Bytes()
}

func buildSOAPFault(code int, description string) []byte {
	var b bytes.Buffer
	b.WriteString(xml.Header)
	b.WriteString(`<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/" s:encodingStyle="http://schemas.xmlsoap.org/soap/encoding/"><s:Body><s:Fault><faultcode>s:Client</faultcode><faultstring>UPnPError</faultstring><detail><UPnPError xmlns="urn:schemas-upnp-org:control-1-0"><errorCode>`)
	fmt.Fprintf(&b, "%d", code)
	b.WriteString(`</errorCode><errorDescription>`)
	_ = xml.EscapeText(&b, []byte(description))
	b.WriteString(`</errorDescription></UPnPError></detail></s:Fault></s:Body></s:Envelope>`)
	return b.Bytes()
}

// parseSOAPArgs extracts the action name and direct child argument text values from a SOAP Envelope.
func parseSOAPArgs(body []byte) (action string, args map[string]string, err error) {
	args = make(map[string]string)
	dec := xml.NewDecoder(bytes.NewReader(body))

	inBody := false
	actionDepth := 0
	depth := 0
	var curArg string
	var curVal strings.Builder

	for {
		tok, err := dec.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			return "", nil, err
		}
		switch t := tok.(type) {
		case xml.StartElement:
			depth++
			if strings.EqualFold(t.Name.Local, "Body") {
				inBody = true
				continue
			}
			if inBody && action == "" {
				action = t.Name.Local
				actionDepth = depth
				continue
			}
			if inBody && action != "" && depth == actionDepth+1 {
				curArg = t.Name.Local
				curVal.Reset()
			}
		case xml.CharData:
			if curArg != "" {
				curVal.Write(t)
			}
		case xml.EndElement:
			if curArg != "" && depth == actionDepth+1 {
				args[curArg] = curVal.String()
				curArg = ""
			}
			if strings.EqualFold(t.Name.Local, "Body") {
				inBody = false
			}
			depth--
		}
	}
	return action, args, nil
}
