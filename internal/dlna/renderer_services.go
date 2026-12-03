package dlna

import (
	"encoding/xml"
	"fmt"
	"strings"
)

type rendererService struct {
	serviceType string
	path        string
	actions     []rendererAction
	variables   []rendererVariable
}

type rendererAction struct {
	name   string
	input  []rendererArgument
	output []rendererArgument
}

type rendererArgument struct {
	name     string
	variable string
}

type rendererVariable struct {
	name     string
	dataType string
}

var rendererServices = []rendererService{
	{
		serviceType: avTransportType,
		path:        avTransportPath,
		actions: []rendererAction{
			{name: "SetAVTransportURI", input: []rendererArgument{{"InstanceID", "A_ARG_TYPE_InstanceID"}, {"CurrentURI", "AVTransportURI"}, {"CurrentURIMetaData", "AVTransportURIMetaData"}}},
			{name: "Play", input: []rendererArgument{{"InstanceID", "A_ARG_TYPE_InstanceID"}, {"Speed", "TransportPlaySpeed"}}},
			{name: "Pause", input: []rendererArgument{{"InstanceID", "A_ARG_TYPE_InstanceID"}}},
			{name: "Stop", input: []rendererArgument{{"InstanceID", "A_ARG_TYPE_InstanceID"}}},
			{name: "Seek", input: []rendererArgument{{"InstanceID", "A_ARG_TYPE_InstanceID"}, {"Unit", "A_ARG_TYPE_SeekMode"}, {"Target", "A_ARG_TYPE_SeekTarget"}}},
			{name: "Next", input: []rendererArgument{{"InstanceID", "A_ARG_TYPE_InstanceID"}}},
			{name: "Previous", input: []rendererArgument{{"InstanceID", "A_ARG_TYPE_InstanceID"}}},
			{name: "GetTransportInfo", input: []rendererArgument{{"InstanceID", "A_ARG_TYPE_InstanceID"}},
				output: []rendererArgument{{"CurrentTransportState", "TransportState"}, {"CurrentTransportStatus", "TransportStatus"}, {"CurrentSpeed", "TransportPlaySpeed"}}},
			// GetMediaInfo, GetDeviceCapabilities, and GetTransportSettings are
			// mandatory AVTransport:1 actions. Control points (notably Windows
			// "Cast to Device") query them before sending SetAVTransportURI, and
			// reject a renderer that answers 401 Invalid Action.
			{name: "GetMediaInfo", input: []rendererArgument{{"InstanceID", "A_ARG_TYPE_InstanceID"}},
				output: []rendererArgument{
					{"NrTracks", "NumberOfTracks"}, {"MediaDuration", "CurrentMediaDuration"},
					{"CurrentURI", "AVTransportURI"}, {"CurrentURIMetaData", "AVTransportURIMetaData"},
					{"NextURI", "NextAVTransportURI"}, {"NextURIMetaData", "NextAVTransportURIMetaData"},
					{"PlayMedium", "PlaybackStorageMedium"}, {"RecordMedium", "RecordStorageMedium"},
					{"WriteStatus", "RecordMediumWriteStatus"},
				}},
			{name: "GetDeviceCapabilities", input: []rendererArgument{{"InstanceID", "A_ARG_TYPE_InstanceID"}},
				output: []rendererArgument{
					{"PlayMedia", "PossiblePlaybackStorageMedia"}, {"RecMedia", "PossibleRecordStorageMedia"},
					{"RecQualityModes", "PossibleRecordQualityModes"},
				}},
			{name: "GetTransportSettings", input: []rendererArgument{{"InstanceID", "A_ARG_TYPE_InstanceID"}},
				output: []rendererArgument{{"PlayMode", "CurrentPlayMode"}, {"RecQualityMode", "CurrentRecordQualityMode"}}},
			{name: "GetPositionInfo", input: []rendererArgument{{"InstanceID", "A_ARG_TYPE_InstanceID"}},
				output: []rendererArgument{
					{"Track", "CurrentTrack"}, {"TrackDuration", "CurrentTrackDuration"}, {"TrackMetaData", "CurrentTrackMetaData"}, {"TrackURI", "CurrentTrackURI"},
					{"RelTime", "RelativeTimePosition"}, {"AbsTime", "AbsoluteTimePosition"}, {"RelCount", "RelativeCounterPosition"}, {"AbsCount", "AbsoluteCounterPosition"},
				}},
		},
		variables: []rendererVariable{
			// AVTransport:1 Table 1 declares AVTransportURI as a string (not
			// uniform resource identifier) and NumberOfTracks as ui4 with an
			// allowed range of 0..1 for a single-resource renderer.
			{"A_ARG_TYPE_InstanceID", "ui4"}, {"AVTransportURI", "string"}, {"AVTransportURIMetaData", "string"},
			{"TransportState", "string"}, {"TransportStatus", "string"}, {"TransportPlaySpeed", "string"},
			{"A_ARG_TYPE_SeekMode", "string"}, {"A_ARG_TYPE_SeekTarget", "string"}, {"CurrentTrack", "ui4"},
			{"CurrentTrackDuration", "string"}, {"CurrentTrackMetaData", "string"}, {"CurrentTrackURI", "string"},
			{"RelativeTimePosition", "string"}, {"AbsoluteTimePosition", "string"}, {"RelativeCounterPosition", "i4"}, {"AbsoluteCounterPosition", "i4"},
			{"NumberOfTracks", "ui4"}, {"CurrentMediaDuration", "string"},
			{"NextAVTransportURI", "string"}, {"NextAVTransportURIMetaData", "string"},
			{"PlaybackStorageMedium", "string"}, {"RecordStorageMedium", "string"}, {"RecordMediumWriteStatus", "string"},
			{"PossiblePlaybackStorageMedia", "string"}, {"PossibleRecordStorageMedia", "string"}, {"PossibleRecordQualityModes", "string"},
			{"CurrentPlayMode", "string"}, {"CurrentRecordQualityMode", "string"},
		},
	},
	{
		serviceType: renderingControlType,
		path:        renderingControlPath,
		actions: []rendererAction{
			{name: "SetVolume", input: []rendererArgument{{"InstanceID", "A_ARG_TYPE_InstanceID"}, {"Channel", "A_ARG_TYPE_Channel"}, {"DesiredVolume", "Volume"}}},
			{name: "GetVolume", input: []rendererArgument{{"InstanceID", "A_ARG_TYPE_InstanceID"}, {"Channel", "A_ARG_TYPE_Channel"}}, output: []rendererArgument{{"CurrentVolume", "Volume"}}},
			{name: "SetMute", input: []rendererArgument{{"InstanceID", "A_ARG_TYPE_InstanceID"}, {"Channel", "A_ARG_TYPE_Channel"}, {"DesiredMute", "Mute"}}},
			{name: "GetMute", input: []rendererArgument{{"InstanceID", "A_ARG_TYPE_InstanceID"}, {"Channel", "A_ARG_TYPE_Channel"}}, output: []rendererArgument{{"CurrentMute", "Mute"}}},
		},
		variables: []rendererVariable{
			{"A_ARG_TYPE_InstanceID", "ui4"}, {"A_ARG_TYPE_Channel", "string"}, {"Volume", "ui2"}, {"Mute", "boolean"},
		},
	},
	{
		serviceType: connectionManagerType,
		path:        connectionManagerPath,
		actions: []rendererAction{
			{name: "GetProtocolInfo", output: []rendererArgument{{"Source", "SourceProtocolInfo"}, {"Sink", "SinkProtocolInfo"}}},
			{name: "GetCurrentConnectionIDs", output: []rendererArgument{{"ConnectionIDs", "CurrentConnectionIDs"}}},
			{name: "GetCurrentConnectionInfo", input: []rendererArgument{{"ConnectionID", "A_ARG_TYPE_ConnectionID"}},
				output: []rendererArgument{
					{"RcsID", "A_ARG_TYPE_RcsID"}, {"AVTransportID", "A_ARG_TYPE_AVTransportID"}, {"ProtocolInfo", "A_ARG_TYPE_ProtocolInfo"},
					{"PeerConnectionManager", "A_ARG_TYPE_ConnectionManager"}, {"PeerConnectionID", "A_ARG_TYPE_ConnectionID"},
					{"Direction", "A_ARG_TYPE_Direction"}, {"Status", "A_ARG_TYPE_ConnectionStatus"},
				}},
		},
		variables: []rendererVariable{
			{"SourceProtocolInfo", "string"}, {"SinkProtocolInfo", "string"}, {"CurrentConnectionIDs", "string"},
			{"A_ARG_TYPE_ConnectionID", "i4"}, {"A_ARG_TYPE_RcsID", "i4"}, {"A_ARG_TYPE_AVTransportID", "i4"},
			{"A_ARG_TYPE_ProtocolInfo", "string"}, {"A_ARG_TYPE_ConnectionManager", "string"}, {"A_ARG_TYPE_Direction", "string"}, {"A_ARG_TYPE_ConnectionStatus", "string"},
		},
	},
}

func (s rendererService) supports(action string) bool {
	for _, candidate := range s.actions {
		if action == candidate.name {
			return true
		}
	}
	return false
}

// requiresInstanceID reports whether action declares an InstanceID input.
// ConnectionManager actions do not, so the handler validates InstanceID only
// for the services that actually take one.
func (s rendererService) requiresInstanceID(action string) bool {
	for _, candidate := range s.actions {
		if action != candidate.name {
			continue
		}
		for _, argument := range candidate.input {
			if argument.name == "InstanceID" {
				return true
			}
		}
		return false
	}
	return false
}

// invalidInstanceIDFault returns the service-table error code for a valid but
// nonzero InstanceID. AVTransport:1 Table 1.1 defines 718 Invalid InstanceID;
// RenderingControl:1 Table 2.1 defines 702 Invalid InstanceID.
func (s rendererService) invalidInstanceIDFault() int {
	if strings.HasPrefix(s.serviceType, "urn:schemas-upnp-org:service:RenderingControl:") {
		return 702
	}
	return 718
}

// The service schemas are fixed for every renderer run.
var rendererDescriptions = func() map[string][]byte {
	descriptions := make(map[string][]byte, len(rendererServices))
	for _, service := range rendererServices {
		descriptions[service.path] = service.buildDescription()
	}
	return descriptions
}()

func (s rendererService) description() []byte {
	return rendererDescriptions[s.path]
}

func (s rendererService) buildDescription() []byte {
	var b strings.Builder
	b.WriteString(xml.Header + `<scpd xmlns="urn:schemas-upnp-org:service-1-0"><specVersion><major>1</major><minor>0</minor></specVersion><actionList>`)
	for _, action := range s.actions {
		fmt.Fprintf(&b, "<action><name>%s</name>", escapeXML(action.name))
		if len(action.input)+len(action.output) > 0 {
			b.WriteString("<argumentList>")
			for _, arg := range action.input {
				writeRendererArgument(&b, arg, "in")
			}
			for _, arg := range action.output {
				writeRendererArgument(&b, arg, "out")
			}
			b.WriteString("</argumentList>")
		}
		b.WriteString("</action>")
	}
	b.WriteString("</actionList><serviceStateTable>")
	for _, variable := range s.variables {
		fmt.Fprintf(&b, `<stateVariable sendEvents="no"><name>%s</name><dataType>%s</dataType>`, escapeXML(variable.name), escapeXML(variable.dataType))
		switch variable.name {
		case "Volume":
			b.WriteString("<allowedValueRange><minimum>0</minimum><maximum>100</maximum><step>1</step></allowedValueRange>")
		case "NumberOfTracks":
			// AVTransport:1 Table 1.6: a single-URI renderer reports at most one
			// track.
			b.WriteString("<allowedValueRange><minimum>0</minimum><maximum>1</maximum></allowedValueRange>")
		}
		b.WriteString("</stateVariable>")
	}
	b.WriteString("</serviceStateTable></scpd>")
	return []byte(b.String())
}

func writeRendererArgument(b *strings.Builder, arg rendererArgument, direction string) {
	fmt.Fprintf(b, "<argument><name>%s</name><direction>%s</direction><relatedStateVariable>%s</relatedStateVariable></argument>", escapeXML(arg.name), escapeXML(direction), escapeXML(arg.variable))
}
