// SPDX-FileCopyrightText: 2026 The Pion community <https://pion.ly>
// SPDX-License-Identifier: MIT

//go:build !js

package webrtc

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pion/ice/v5"
	"github.com/pion/webrtc/v5/pkg/media"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var errReceiveOfferTimeout = fmt.Errorf("timed out waiting to receive offer")

func TestStatsTimestampTime(t *testing.T) {
	for _, test := range []struct {
		Timestamp StatsTimestamp
		WantTime  time.Time
	}{
		{
			Timestamp: 0,
			WantTime:  time.Unix(0, 0),
		},
		{
			Timestamp: 1,
			WantTime:  time.Unix(0, 1e6),
		},
		{
			Timestamp: 0.001,
			WantTime:  time.Unix(0, 1e3),
		},
	} {
		assert.Equal(t, test.WantTime.UTC(), test.Timestamp.Time())
	}
}

type statSample struct {
	name  string
	stats Stats
	json  string
}

func getStatsSamples() []statSample { //nolint:cyclop
	codecStats := CodecStats{
		Timestamp:      1688978831527.718,
		Type:           StatsTypeCodec,
		ID:             "COT01_111_minptime=10;useinbandfec=1",
		PayloadType:    111,
		TransportID:    "T01",
		MimeType:       "audio/opus",
		ClockRate:      48000,
		Channels:       2,
		SDPFmtpLine:    "minptime=10;useinbandfec=1",
		Implementation: "libvpx",
	}
	codecStatsJSON := `
{
	"timestamp": 1688978831527.718,
	"type": "codec",
	"id": "COT01_111_minptime=10;useinbandfec=1",
	"payloadType": 111,
	"transportId": "T01",
	"mimeType": "audio/opus",
	"clockRate": 48000,
	"channels": 2,
	"sdpFmtpLine": "minptime=10;useinbandfec=1",
	"implementation": "libvpx"
}
`
	inboundRTPStreamStats := InboundRTPStreamStats{
		ReceivedRTPStreamStats: ReceivedRTPStreamStats{
			RTPStreamStats: RTPStreamStats{
				Timestamp:   1688978831527.718,
				ID:          "IT01A2184088143",
				Type:        StatsTypeInboundRTP,
				SSRC:        2184088143,
				Kind:        "audio",
				TransportID: "T01",
				CodecID:     "CIT01_111_minptime=10;useinbandfec=1",
			},
			PacketsReceived: 6,
			PacketsLost:     7,
			Jitter:          8,
		},
		Rid:                            "q",
		Mid:                            "1",
		TotalProcessingDelay:           23,
		NACKCount:                      3,
		JitterBufferDelay:              24,
		JitterBufferTargetDelay:        25,
		JitterBufferEmittedCount:       26,
		JitterBufferMinimumDelay:       27,
		TotalSamplesReceived:           28,
		ConcealedSamples:               29,
		SilentConcealedSamples:         30,
		ConcealmentEvents:              31,
		InsertedSamplesForDeceleration: 32,
		RemovedSamplesForAcceleration:  33,
		AudioLevel:                     34,
		TotalAudioEnergy:               35,
		TotalSamplesDuration:           36,
		PacketsDiscarded:               9,
		TrackIdentifier:                "d57dbc4b-484b-4b40-9088-d3150e3a2010",
		RemoteID:                       "ROA2184088143",
		LastPacketReceivedTimestamp:    1689668364374.181,
		HeaderBytesReceived:            45,
		FECPacketsReceived:             19,
		FECPacketsDiscarded:            46,
		BytesReceived:                  20,
		PerDSCPPacketsReceived: map[string]uint32{
			"123": 23,
		},
	}
	inboundRTPStreamStatsJSON := `
{
  "mid": "1",
  "rid": "q",
  "timestamp": 1688978831527.718,
  "id": "IT01A2184088143",
  "type": "inbound-rtp",
  "ssrc": 2184088143,
  "kind": "audio",
  "transportId": "T01",
  "codecId": "CIT01_111_minptime=10;useinbandfec=1",
  "totalProcessingDelay": 23,
  "nackCount": 3,
  "jitterBufferDelay": 24,
  "jitterBufferTargetDelay": 25,
  "jitterBufferEmittedCount": 26,
  "jitterBufferMinimumDelay": 27,
  "totalSamplesReceived": 28,
  "concealedSamples": 29,
  "silentConcealedSamples": 30,
  "concealmentEvents": 31,
  "insertedSamplesForDeceleration": 32,
  "removedSamplesForAcceleration": 33,
  "audioLevel": 34,
  "totalAudioEnergy": 35,
  "totalSamplesDuration": 36,
  "packetsReceived": 6,
  "packetsLost": 7,
  "jitter": 8,
  "packetsDiscarded": 9,
  "trackIdentifier": "d57dbc4b-484b-4b40-9088-d3150e3a2010",
  "remoteId": "ROA2184088143",
  "lastPacketReceivedTimestamp": 1689668364374.181,
  "headerBytesReceived": 45,
  "fecPacketsReceived": 19,
  "fecPacketsDiscarded": 46,
  "bytesReceived": 20,
  "perDscpPacketsReceived": {
    "123": 23
  }
}
`
	outboundRTPStreamStats := OutboundRTPStreamStats{
		SentRTPStreamStats: SentRTPStreamStats{
			RTPStreamStats: RTPStreamStats{
				Timestamp:   1688978831527.718,
				Type:        StatsTypeOutboundRTP,
				ID:          "OT01A2184088143",
				SSRC:        2184088143,
				Kind:        "video",
				TransportID: "T01",
				CodecID:     "COT01_111_minptime=10;useinbandfec=1",
			},
			PacketsSent: 6,
			BytesSent:   9,
		},
		Mid:                      "1",
		Rid:                      "hi",
		HeaderBytesSent:          24,
		RetransmittedPacketsSent: 25,
		RetransmittedBytesSent:   26,
		FIRCount:                 1,
		PLICount:                 2,
		NACKCount:                3,
		QPSum:                    5,
		RemoteID:                 "ROA2184088143",
		LastPacketSentTimestamp:  11,
		TargetBitrate:            12,
		FrameWidth:               28,
		FrameHeight:              29,
		FramesPerSecond:          30,
		FramesSent:               31,
		HugeFramesSent:           32,
		FramesEncoded:            13,
		KeyFramesEncoded:         33,
		TotalEncodeTime:          14,
		TotalPacketSendDelay:     34,
		QualityLimitationReason:  "cpu",
		QualityLimitationDurations: map[string]float64{
			"none":      16,
			"cpu":       17,
			"bandwidth": 18,
			"other":     19,
		},
		QualityLimitationResolutionChanges: 35,
		PerDSCPPacketsSent: map[string]uint32{
			"123": 23,
		},
		Active:                true,
		EncoderImplementation: "libvpx",
		PowerEfficientEncoder: true,
		ScalabilityMode:       "L1T1",
	}
	outboundRTPStreamStatsJSON := `
{
  "mid": "1",
  "rid": "hi",
  "timestamp": 1688978831527.718,
  "type": "outbound-rtp",
  "id": "OT01A2184088143",
  "ssrc": 2184088143,
  "kind": "video",
  "transportId": "T01",
  "codecId": "COT01_111_minptime=10;useinbandfec=1",
  "headerBytesSent": 24,
  "retransmittedPacketsSent": 25,
  "retransmittedBytesSent": 26,
  "firCount": 1,
  "pliCount": 2,
  "nackCount": 3,
  "qpSum": 5,
  "packetsSent": 6,
  "bytesSent": 9,
  "remoteId": "ROA2184088143",
  "lastPacketSentTimestamp": 11,
  "targetBitrate": 12,
  "frameWidth": 28,
  "frameHeight": 29,
  "framesPerSecond": 30,
  "framesSent": 31,
  "hugeFramesSent": 32,
  "framesEncoded": 13,
  "keyFramesEncoded": 33,
  "totalEncodeTime": 14,
  "totalPacketSendDelay": 34,
  "qualityLimitationReason": "cpu",
  "qualityLimitationDurations": {
    "none": 16,
    "cpu": 17,
    "bandwidth": 18,
    "other": 19
  },
  "qualityLimitationResolutionChanges": 35,
  "perDscpPacketsSent": {
    "123": 23
  },
  "active": true,
  "encoderImplementation": "libvpx",
  "powerEfficientEncoder": true,
  "scalabilityMode": "L1T1"
}
`
	remoteInboundRTPStreamStats := RemoteInboundRTPStreamStats{
		ReceivedRTPStreamStats: ReceivedRTPStreamStats{
			RTPStreamStats: RTPStreamStats{
				Timestamp:   1688978831527.718,
				Type:        StatsTypeRemoteInboundRTP,
				ID:          "RIA2184088143",
				SSRC:        2184088143,
				Kind:        "audio",
				TransportID: "T01",
				CodecID:     "COT01_111_minptime=10;useinbandfec=1",
			},
			PacketsReceived: 6,
			PacketsLost:     7,
			Jitter:          8,
		},
		LocalID:                   "RIA2184088143",
		RoundTripTime:             19,
		TotalRoundTripTime:        21,
		FractionLost:              20,
		RoundTripTimeMeasurements: 22,
	}
	remoteInboundRTPStreamStatsJSON := `
{
  "timestamp": 1688978831527.718,
  "type": "remote-inbound-rtp",
  "id": "RIA2184088143",
  "ssrc": 2184088143,
  "kind": "audio",
  "transportId": "T01",
  "codecId": "COT01_111_minptime=10;useinbandfec=1",
  "packetsReceived": 6,
  "packetsLost": 7,
  "jitter": 8,
  "localId": "RIA2184088143",
  "roundTripTime": 19,
  "totalRoundTripTime": 21,
  "fractionLost": 20,
  "roundTripTimeMeasurements": 22
}
`
	remoteOutboundRTPStreamStats := RemoteOutboundRTPStreamStats{
		SentRTPStreamStats: SentRTPStreamStats{
			RTPStreamStats: RTPStreamStats{
				Timestamp:   1688978831527.718,
				Type:        StatsTypeRemoteOutboundRTP,
				ID:          "ROA2184088143",
				SSRC:        2184088143,
				Kind:        "audio",
				TransportID: "T01",
				CodecID:     "CIT01_111_minptime=10;useinbandfec=1",
			},
			PacketsSent: 1259,
			BytesSent:   92654,
		},
		LocalID:                   "IT01A2184088143",
		RemoteTimestamp:           1689668361298,
		ReportsSent:               9,
		RoundTripTime:             10,
		TotalRoundTripTime:        11,
		RoundTripTimeMeasurements: 12,
	}
	remoteOutboundRTPStreamStatsJSON := `
{
  "timestamp": 1688978831527.718,
  "type": "remote-outbound-rtp",
  "id": "ROA2184088143",
  "ssrc": 2184088143,
  "kind": "audio",
  "transportId": "T01",
  "codecId": "CIT01_111_minptime=10;useinbandfec=1",
  "packetsSent": 1259,
  "bytesSent": 92654,
  "localId": "IT01A2184088143",
  "remoteTimestamp": 1689668361298,
  "reportsSent": 9,
  "roundTripTime": 10,
  "totalRoundTripTime": 11,
  "roundTripTimeMeasurements": 12
}
`
	audioSourceStats := AudioSourceStats{
		Timestamp:                 1689668364374.479,
		Type:                      StatsTypeMediaSource,
		ID:                        "SA5",
		TrackIdentifier:           "d57dbc4b-484b-4b40-9088-d3150e3a2010",
		Kind:                      "audio",
		AudioLevel:                0.0030518509475997192,
		TotalAudioEnergy:          0.0024927631236904358,
		TotalSamplesDuration:      28.360000000001634,
		EchoReturnLoss:            -30,
		EchoReturnLossEnhancement: 0.17551203072071075,
		DroppedSamplesDuration:    0.1,
		DroppedSamplesEvents:      2,
		TotalCaptureDelay:         0.3,
		TotalSamplesCaptured:      4,
	}
	audioSourceStatsJSON := `
{
  "timestamp": 1689668364374.479,
  "type": "media-source",
  "id": "SA5",
  "trackIdentifier": "d57dbc4b-484b-4b40-9088-d3150e3a2010",
  "kind": "audio",
  "audioLevel": 0.0030518509475997192,
  "totalAudioEnergy": 0.0024927631236904358,
  "totalSamplesDuration": 28.360000000001634,
  "echoReturnLoss": -30,
  "echoReturnLossEnhancement": 0.17551203072071075,
  "droppedSamplesDuration": 0.1,
  "droppedSamplesEvents": 2,
  "totalCaptureDelay": 0.3,
  "totalSamplesCaptured": 4
}
`
	videoSourceStats := VideoSourceStats{
		Timestamp:       1689668364374.479,
		Type:            StatsTypeMediaSource,
		ID:              "SV6",
		TrackIdentifier: "d7f11739-d395-42e9-af87-5dfa1cc10ee0",
		Kind:            "video",
		Width:           640,
		Height:          480,
		Frames:          850,
		FramesPerSecond: 30,
	}
	videoSourceStatsJSON := `
{
  "timestamp": 1689668364374.479,
  "type": "media-source",
  "id": "SV6",
  "trackIdentifier": "d7f11739-d395-42e9-af87-5dfa1cc10ee0",
  "kind": "video",
  "width": 640,
  "height": 480,
  "frames": 850,
  "framesPerSecond": 30
}
`
	audioPlayoutStats := AudioPlayoutStats{
		Timestamp:                  1689668364374.181,
		Type:                       StatsTypeMediaPlayout,
		ID:                         "AP",
		Kind:                       "audio",
		SynthesizedSamplesDuration: 1,
		SynthesizedSamplesEvents:   2,
		TotalSamplesDuration:       593.5,
		TotalPlayoutDelay:          1062194.11536,
		TotalSamplesCount:          28488000,
	}
	audioPlayoutStatsJSON := `
{
  "timestamp": 1689668364374.181,
  "type": "media-playout",
  "id": "AP",
  "kind": "audio",
  "synthesizedSamplesDuration": 1,
  "synthesizedSamplesEvents": 2,
  "totalSamplesDuration": 593.5,
  "totalPlayoutDelay": 1062194.11536,
  "totalSamplesCount": 28488000
}
`
	peerConnectionStats := PeerConnectionStats{
		Timestamp:             1688978831527.718,
		Type:                  StatsTypePeerConnection,
		ID:                    "P",
		DataChannelsOpened:    1,
		DataChannelsClosed:    2,
		DataChannelsRequested: 3,
		DataChannelsAccepted:  4,
	}
	peerConnectionStatsJSON := `
{
  "timestamp": 1688978831527.718,
  "type": "peer-connection",
  "id": "P",
  "dataChannelsOpened": 1,
  "dataChannelsClosed": 2,
  "dataChannelsRequested": 3,
  "dataChannelsAccepted": 4
}
`
	dataChannelStats := DataChannelStats{
		Timestamp:             1688978831527.718,
		Type:                  StatsTypeDataChannel,
		ID:                    "D1",
		Label:                 "display",
		Protocol:              "protocol",
		DataChannelIdentifier: 1,
		State:                 DataChannelStateOpen,
		MessagesSent:          1,
		BytesSent:             16,
		MessagesReceived:      2,
		BytesReceived:         20,
	}
	dataChannelStatsJSON := `
{
  "timestamp": 1688978831527.718,
  "type": "data-channel",
  "id": "D1",
  "label": "display",
  "protocol": "protocol",
  "dataChannelIdentifier": 1,
  "state": "open",
  "messagesSent": 1,
  "bytesSent": 16,
  "messagesReceived": 2,
  "bytesReceived": 20
}
`
	transportStats := TransportStats{
		Timestamp:               1688978831527.718,
		Type:                    StatsTypeTransport,
		ID:                      "T01",
		PacketsSent:             60,
		PacketsReceived:         8,
		BytesSent:               6517,
		BytesReceived:           1159,
		ICERole:                 ICERoleControlling,
		DTLSState:               DTLSTransportStateConnected,
		ICEState:                ICETransportStateConnected,
		SelectedCandidatePairID: "CPxIhBDNnT_sPDhy1TB",
		//nolint:lll
		LocalCertificateID: "CFF4:4F:C4:C7:F3:31:6C:B9:D5:AD:19:64:05:9F:2F:E9:00:70:56:1E:BA:92:29:3A:08:CE:1B:27:CF:2D:AB:24",
		//nolint:lll
		RemoteCertificateID: "CF62:AF:88:F7:F3:0F:D6:C4:93:91:1E:AD:52:F0:A4:12:04:F9:48:E7:06:16:BA:A3:86:26:8F:1E:38:1C:48:49",
		TLSVersion:          "FEFD",
		DTLSCipher:          "TLS_ECDHE_ECDSA_WITH_AES_128_GCM_SHA256",
		SRTPCipher:          "SRTP_AES128_CM_HMAC_SHA1_80",
	}
	//nolint:lll
	transportStatsJSON := `
{
  "timestamp": 1688978831527.718,
  "type": "transport",
  "id": "T01",
  "packetsSent": 60,
  "packetsReceived": 8,
  "bytesSent": 6517,
  "bytesReceived": 1159,
  "iceRole": "controlling",
  "dtlsState": "connected",
  "iceState": "connected",
  "selectedCandidatePairId": "CPxIhBDNnT_sPDhy1TB",
  "localCertificateId": "CFF4:4F:C4:C7:F3:31:6C:B9:D5:AD:19:64:05:9F:2F:E9:00:70:56:1E:BA:92:29:3A:08:CE:1B:27:CF:2D:AB:24",
  "remoteCertificateId": "CF62:AF:88:F7:F3:0F:D6:C4:93:91:1E:AD:52:F0:A4:12:04:F9:48:E7:06:16:BA:A3:86:26:8F:1E:38:1C:48:49",
  "tlsVersion": "FEFD",
  "dtlsCipher": "TLS_ECDHE_ECDSA_WITH_AES_128_GCM_SHA256",
  "srtpCipher": "SRTP_AES128_CM_HMAC_SHA1_80"
}
`
	iceCandidatePairStats := ICECandidatePairStats{
		Timestamp:                     1688978831527.718,
		Type:                          StatsTypeCandidatePair,
		ID:                            "CPxIhBDNnT_LlMJOnBv",
		TransportID:                   "T01",
		LocalCandidateID:              "IxIhBDNnT",
		RemoteCandidateID:             "ILlMJOnBv",
		State:                         "waiting",
		Nominated:                     true,
		PacketsSent:                   1,
		PacketsReceived:               2,
		BytesSent:                     3,
		BytesReceived:                 4,
		LastPacketSentTimestamp:       5,
		LastPacketReceivedTimestamp:   6,
		FirstRequestTimestamp:         7,
		LastRequestTimestamp:          8,
		FirstResponseTimestamp:        9,
		LastResponseTimestamp:         9,
		FirstRequestReceivedTimestamp: 9,
		LastRequestReceivedTimestamp:  9,
		TotalRoundTripTime:            10,
		CurrentRoundTripTime:          11,
		AvailableOutgoingBitrate:      12,
		AvailableIncomingBitrate:      13,
		CircuitBreakerTriggerCount:    14,
		RequestsReceived:              15,
		RequestsSent:                  16,
		ResponsesReceived:             17,
		ResponsesSent:                 18,
		RetransmissionsReceived:       19,
		RetransmissionsSent:           20,
		ConsentRequestsSent:           21,
		ConsentExpiredTimestamp:       22,
		PacketsDiscardedOnSend:        23,
		BytesDiscardedOnSend:          24,
	}
	iceCandidatePairStatsJSON := `
{
  "timestamp": 1688978831527.718,
  "type": "candidate-pair",
  "id": "CPxIhBDNnT_LlMJOnBv",
  "transportId": "T01",
  "localCandidateId": "IxIhBDNnT",
  "remoteCandidateId": "ILlMJOnBv",
  "state": "waiting",
  "nominated": true,
  "packetsSent": 1,
  "packetsReceived": 2,
  "bytesSent": 3,
  "bytesReceived": 4,
  "lastPacketSentTimestamp": 5,
  "lastPacketReceivedTimestamp": 6,
  "firstRequestTimestamp": 7,
  "lastRequestTimestamp": 8,
  "firstResponseTimestamp": 9,
  "lastResponseTimestamp": 9,
  "firstRequestReceivedTimestamp": 9,
  "lastRequestReceivedTimestamp": 9,
  "totalRoundTripTime": 10,
  "currentRoundTripTime": 11,
  "availableOutgoingBitrate": 12,
  "availableIncomingBitrate": 13,
  "circuitBreakerTriggerCount": 14,
  "requestsReceived": 15,
  "requestsSent": 16,
  "responsesReceived": 17,
  "responsesSent": 18,
  "retransmissionsReceived": 19,
  "retransmissionsSent": 20,
  "consentRequestsSent": 21,
  "consentExpiredTimestamp": 22,
  "packetsDiscardedOnSend": 23,
  "bytesDiscardedOnSend": 24
}
`
	localIceCandidateStats := ICECandidateStats{
		Timestamp:     1688978831527.718,
		Type:          StatsTypeLocalCandidate,
		ID:            "ILO8S8KYr",
		TransportID:   "T01",
		NetworkType:   "wifi",
		Address:       "192.168.0.36",
		Port:          65400,
		Protocol:      "udp",
		CandidateType: ICECandidateTypeHost,
		Priority:      2122260223,
		URL:           "example.com",
		RelayProtocol: "tcp",
	}
	localIceCandidateStatsJSON := `
{
  "timestamp": 1688978831527.718,
  "type": "local-candidate",
  "id": "ILO8S8KYr",
  "transportId": "T01",
  "networkType": "wifi",
  "address": "192.168.0.36",
  "port": 65400,
  "protocol": "udp",
  "candidateType": "host",
  "priority": 2122260223,
  "url": "example.com",
  "relayProtocol": "tcp"
}
`
	remoteIceCandidateStats := ICECandidateStats{
		Timestamp:     1689668364374.181,
		Type:          StatsTypeRemoteCandidate,
		ID:            "IGPGeswsH",
		TransportID:   "T01",
		Address:       "10.213.237.226",
		Port:          50618,
		Protocol:      "udp",
		CandidateType: ICECandidateTypeHost,
		Priority:      2122194687,
		URL:           "example.com",
		RelayProtocol: "tcp",
	}
	remoteIceCandidateStatsJSON := `
{
  "timestamp": 1689668364374.181,
  "type": "remote-candidate",
  "id": "IGPGeswsH",
  "transportId": "T01",
  "address": "10.213.237.226",
  "port": 50618,
  "protocol": "udp",
  "candidateType": "host",
  "priority": 2122194687,
  "url": "example.com",
  "relayProtocol": "tcp"
}
`
	certificateStats := CertificateStats{
		Timestamp: 1689668364374.479,
		Type:      StatsTypeCertificate,
		//nolint:lll
		ID: "CF23:AB:FA:0B:0E:DF:12:34:D3:6C:EA:83:43:BD:79:39:87:39:11:49:41:8A:63:0E:17:B1:3F:94:FA:E3:62:20",
		//nolint:lll
		Fingerprint:          "23:AB:FA:0B:0E:DF:12:34:D3:6C:EA:83:43:BD:79:39:87:39:11:49:41:8A:63:0E:17:B1:3F:94:FA:E3:62:20",
		FingerprintAlgorithm: "sha-256",
		//nolint:lll
		Base64Certificate: "MIIBFjCBvKADAgECAggAwlrxojpmgTAKBggqhkjOPQQDAjARMQ8wDQYDVQQDDAZXZWJSVEMwHhcNMjMwNzE3MDgxODU2WhcNMjMwODE3MDgxODU2WjARMQ8wDQYDVQQDDAZXZWJSVEMwWTATBgcqhkjOPQIBBggqhkjOPQMBBwNCAARKETeS9qNGe3ltwp+q2KgsYWsJLFCJGap4L2aa862sPijHeuzLgO2bju/mosJN0Li7mXhuKBOsCkCMU7vZHVVVMAoGCCqGSM49BAMCA0kAMEYCIQDXyuyMMrgzd+w3c4h3vPn9AzLcf9CHVHRGYyy5ReI/hgIhALkXfaZ96TQRf5FI2mBJJUX9O/q4Poe3wNZxxWeDcYN+",
		//nolint:lll
		IssuerCertificateID: "CF62:AF:88:F7:F3:0F:D6:C4:93:91:1E:AD:52:F0:A4:12:04:F9:48:E7:06:16:BA:A3:86:26:8F:1E:38:1C:48:49",
	}
	//nolint:lll
	certificateStatsJSON := `
{
  "timestamp": 1689668364374.479,
  "type": "certificate",
  "id": "CF23:AB:FA:0B:0E:DF:12:34:D3:6C:EA:83:43:BD:79:39:87:39:11:49:41:8A:63:0E:17:B1:3F:94:FA:E3:62:20",
  "fingerprint": "23:AB:FA:0B:0E:DF:12:34:D3:6C:EA:83:43:BD:79:39:87:39:11:49:41:8A:63:0E:17:B1:3F:94:FA:E3:62:20",
  "fingerprintAlgorithm": "sha-256",
  "base64Certificate": "MIIBFjCBvKADAgECAggAwlrxojpmgTAKBggqhkjOPQQDAjARMQ8wDQYDVQQDDAZXZWJSVEMwHhcNMjMwNzE3MDgxODU2WhcNMjMwODE3MDgxODU2WjARMQ8wDQYDVQQDDAZXZWJSVEMwWTATBgcqhkjOPQIBBggqhkjOPQMBBwNCAARKETeS9qNGe3ltwp+q2KgsYWsJLFCJGap4L2aa862sPijHeuzLgO2bju/mosJN0Li7mXhuKBOsCkCMU7vZHVVVMAoGCCqGSM49BAMCA0kAMEYCIQDXyuyMMrgzd+w3c4h3vPn9AzLcf9CHVHRGYyy5ReI/hgIhALkXfaZ96TQRf5FI2mBJJUX9O/q4Poe3wNZxxWeDcYN+",
  "issuerCertificateId": "CF62:AF:88:F7:F3:0F:D6:C4:93:91:1E:AD:52:F0:A4:12:04:F9:48:E7:06:16:BA:A3:86:26:8F:1E:38:1C:48:49"
}
`

	return []statSample{
		{
			name:  "codec_stats",
			stats: codecStats,
			json:  codecStatsJSON,
		},
		{
			name:  "inbound_rtp_stream_stats",
			stats: inboundRTPStreamStats,
			json:  inboundRTPStreamStatsJSON,
		},
		{
			name:  "outbound_rtp_stream_stats",
			stats: outboundRTPStreamStats,
			json:  outboundRTPStreamStatsJSON,
		},
		{
			name:  "remote_inbound_rtp_stream_stats",
			stats: remoteInboundRTPStreamStats,
			json:  remoteInboundRTPStreamStatsJSON,
		},
		{
			name:  "remote_outbound_rtp_stream_stats",
			stats: remoteOutboundRTPStreamStats,
			json:  remoteOutboundRTPStreamStatsJSON,
		},
		{
			name:  "audio_source_stats",
			stats: audioSourceStats,
			json:  audioSourceStatsJSON,
		},
		{
			name:  "video_source_stats",
			stats: videoSourceStats,
			json:  videoSourceStatsJSON,
		},
		{
			name:  "audio_playout_stats",
			stats: audioPlayoutStats,
			json:  audioPlayoutStatsJSON,
		},
		{
			name:  "peer_connection_stats",
			stats: peerConnectionStats,
			json:  peerConnectionStatsJSON,
		},
		{
			name:  "data_channel_stats",
			stats: dataChannelStats,
			json:  dataChannelStatsJSON,
		},
		{
			name:  "transport_stats",
			stats: transportStats,
			json:  transportStatsJSON,
		},
		{
			name:  "ice_candidate_pair_stats",
			stats: iceCandidatePairStats,
			json:  iceCandidatePairStatsJSON,
		},
		{
			name:  "local_ice_candidate_stats",
			stats: localIceCandidateStats,
			json:  localIceCandidateStatsJSON,
		},
		{
			name:  "remote_ice_candidate_stats",
			stats: remoteIceCandidateStats,
			json:  remoteIceCandidateStatsJSON,
		},
		{
			name:  "certificate_stats",
			stats: certificateStats,
			json:  certificateStatsJSON,
		},
	}
}

func TestStatsMarshal(t *testing.T) {
	for _, test := range getStatsSamples() {
		t.Run(test.name+"_marshal", func(t *testing.T) {
			actualJSON, err := json.Marshal(test.stats)
			require.NoError(t, err)

			assert.JSONEq(t, test.json, string(actualJSON))
		})
	}
}

func TestRTPStreamStatsMarshalKindGating(t *testing.T) {
	marshalMembers := func(t *testing.T, stats Stats) map[string]any {
		t.Helper()
		data, err := json.Marshal(stats)
		require.NoError(t, err)
		members := map[string]any{}
		require.NoError(t, json.Unmarshal(data, &members))

		return members
	}

	audio := marshalMembers(t, InboundRTPStreamStats{
		ReceivedRTPStreamStats: ReceivedRTPStreamStats{
			RTPStreamStats: RTPStreamStats{
				Type: StatsTypeInboundRTP,
				Kind: "audio",
			},
		},
		FrameWidth: 640,
	})
	assert.Contains(t, audio, "audioLevel")
	assert.Contains(t, audio, "packetsReceived")
	for _, member := range inboundRTPVideoOnlyMembers {
		assert.NotContains(t, audio, member)
	}

	video := marshalMembers(t, InboundRTPStreamStats{
		ReceivedRTPStreamStats: ReceivedRTPStreamStats{
			RTPStreamStats: RTPStreamStats{
				Type: StatsTypeInboundRTP,
				Kind: "video",
			},
		},
		AudioLevel: 0.5,
	})
	assert.Equal(t, float64(0), video["framesDecoded"])
	assert.Contains(t, video, "packetsReceived")
	for _, member := range inboundRTPAudioOnlyMembers {
		assert.NotContains(t, video, member)
	}

	outboundAudio := marshalMembers(t, OutboundRTPStreamStats{
		SentRTPStreamStats: SentRTPStreamStats{
			RTPStreamStats: RTPStreamStats{
				Type: StatsTypeOutboundRTP,
				Kind: "audio",
			},
		},
		Rid: "hi",
	})
	assert.Contains(t, outboundAudio, "packetsSent")
	for _, member := range outboundRTPVideoOnlyMembers {
		assert.NotContains(t, outboundAudio, member)
	}
	assert.Contains(t, marshalMembers(t, OutboundRTPStreamStats{
		SentRTPStreamStats: SentRTPStreamStats{
			RTPStreamStats: RTPStreamStats{
				Type: StatsTypeOutboundRTP,
				Kind: "video",
			},
		},
	}), "framesEncoded")
}

func TestStatsUnmarshal(t *testing.T) {
	for _, test := range getStatsSamples() {
		t.Run(test.name+"_unmarshal", func(t *testing.T) {
			actualStats, err := UnmarshalStatsJSON([]byte(test.json))
			require.NoError(t, err)

			assert.Equal(t, test.stats, actualStats)
		})
	}
}

func waitWithTimeout(t *testing.T, event string, done <-chan struct{}) {
	t.Helper()

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		require.FailNowf(t, "timed out", "waiting for %s", event)
	}
}

func getConnectionStats(t *testing.T, report StatsReport, pc *PeerConnection) PeerConnectionStats {
	t.Helper()

	stats, ok := report.GetConnectionStats(pc)
	assert.True(t, ok)
	assert.Equal(t, stats.Type, StatsTypePeerConnection)

	return stats
}

func getDataChannelStats(t *testing.T, report StatsReport, dc *DataChannel) DataChannelStats {
	t.Helper()

	stats, ok := report.GetDataChannelStats(dc)
	assert.True(t, ok)
	assert.Equal(t, stats.Type, StatsTypeDataChannel)

	return stats
}

func getTransportStats(t *testing.T, report StatsReport, transport *DTLSTransport) TransportStats {
	t.Helper()

	transportStats, ok := report.GetTransportStats(transport)
	require.True(t, ok)
	assert.Equal(t, transportStats.Type, StatsTypeTransport)

	return transportStats
}

func getSctpTransportStats(t *testing.T, report StatsReport) SCTPTransportStats {
	t.Helper()

	stats, ok := report["sctpTransport"]
	assert.True(t, ok)
	transportStats, ok := stats.(SCTPTransportStats)
	assert.True(t, ok)
	assert.Equal(t, transportStats.Type, StatsTypeSCTPTransport)

	return transportStats
}

func assertRemoteCertificateStats(
	t *testing.T,
	report StatsReport, transportStats TransportStats,
	peerReport StatsReport, peerTransportStats TransportStats,
) {
	t.Helper()

	remote, ok := report[transportStats.RemoteCertificateID].(CertificateStats)
	require.True(t, ok)
	peerLocal, ok := peerReport[peerTransportStats.LocalCertificateID].(CertificateStats)
	require.True(t, ok)
	assert.Equal(t, peerLocal.Fingerprint, remote.Fingerprint)
	assert.Equal(t, peerLocal.Base64Certificate, remote.Base64Certificate)
	assert.Empty(t, remote.IssuerCertificateID)
}

func getCertificateStats(t *testing.T, report StatsReport, certificate *Certificate) CertificateStats {
	t.Helper()

	certificateStats, ok := report.GetCertificateStats(certificate)
	assert.True(t, ok)
	assert.Equal(t, certificateStats.Type, StatsTypeCertificate)
	assert.Equal(t, base64.StdEncoding.EncodeToString(certificate.x509Cert.Raw), certificateStats.Base64Certificate)
	assert.Empty(t, certificateStats.IssuerCertificateID)

	return certificateStats
}

func findLocalCandidateStats(report StatsReport) []ICECandidateStats {
	result := []ICECandidateStats{}
	for _, s := range report {
		stats, ok := s.(ICECandidateStats)
		if ok && stats.Type == StatsTypeLocalCandidate {
			result = append(result, stats)
		}
	}

	return result
}

func findRemoteCandidateStats(report StatsReport) []ICECandidateStats {
	result := []ICECandidateStats{}
	for _, s := range report {
		stats, ok := s.(ICECandidateStats)
		if ok && stats.Type == StatsTypeRemoteCandidate {
			result = append(result, stats)
		}
	}

	return result
}

func findCandidatePairStats(t *testing.T, report StatsReport) []ICECandidatePairStats {
	t.Helper()

	result := []ICECandidatePairStats{}
	for _, s := range report {
		stats, ok := s.(ICECandidatePairStats)
		if ok {
			assert.Equal(t, StatsTypeCandidatePair, stats.Type)
			result = append(result, stats)
		}
	}

	return result
}

func findInboundRTPStats(report StatsReport) []InboundRTPStreamStats {
	result := []InboundRTPStreamStats{}
	for _, s := range report {
		if stats, ok := s.(InboundRTPStreamStats); ok {
			result = append(result, stats)
		}
	}

	return result
}

func findInboundRTPStatsBySSRC(report StatsReport, ssrc SSRC) []InboundRTPStreamStats {
	result := []InboundRTPStreamStats{}
	for _, s := range report {
		if stats, ok := s.(InboundRTPStreamStats); ok && stats.SSRC == ssrc {
			result = append(result, stats)
		}
	}

	return result
}

func findOutboundRTPStatsBySSRC(report StatsReport, ssrc SSRC) []OutboundRTPStreamStats {
	result := []OutboundRTPStreamStats{}
	for _, s := range report {
		if stats, ok := s.(OutboundRTPStreamStats); ok && stats.SSRC == ssrc {
			result = append(result, stats)
		}
	}

	return result
}

func assertInboundRTPStats(t *testing.T, report StatsReport, pc *PeerConnection) {
	t.Helper()

	for _, receiver := range pc.GetReceivers() {
		for _, tr := range receiver.Tracks() {
			if tr.SSRC() == 0 {
				continue
			}
			matches := findInboundRTPStatsBySSRC(report, tr.SSRC())
			require.NotEmpty(t, matches)

			for _, inboundStats := range matches {
				assert.Equal(t, StatsTypeInboundRTP, inboundStats.Type)
				assert.Equal(t, tr.SSRC(), inboundStats.SSRC)
				assert.Equal(t, tr.ID(), inboundStats.TrackIdentifier)
				assert.NotEmpty(t, inboundStats.Kind)
				transportStats := getTransportStats(t, report, receiver.Transport())
				assert.Equal(t, transportStats.ID, inboundStats.TransportID)
				codecStats, ok := report[inboundStats.CodecID].(CodecStats)
				require.True(t, ok)
				assert.Equal(t, tr.Codec().MimeType, codecStats.MimeType)
				assert.Equal(t, tr.Codec().PayloadType, codecStats.PayloadType)
				assert.Equal(t, transportStats.ID, codecStats.TransportID)
				assert.Greater(t, inboundStats.PacketsReceived, uint64(0))
				assert.GreaterOrEqual(t, inboundStats.PacketsLost, int64(0))
				assert.Greater(t, inboundStats.BytesReceived, uint64(0))
				assert.GreaterOrEqual(t, inboundStats.Jitter, 0.0)
				assert.GreaterOrEqual(t, inboundStats.HeaderBytesReceived, uint64(0))
				assert.GreaterOrEqual(t, inboundStats.LastPacketReceivedTimestamp, StatsTimestamp(0))
				assert.GreaterOrEqual(t, inboundStats.FIRCount, uint32(0))
				assert.GreaterOrEqual(t, inboundStats.PLICount, uint32(0))
				assert.GreaterOrEqual(t, inboundStats.NACKCount, uint32(0))
			}
		}
	}
}

func assertOutboundRTPStats(t *testing.T, report StatsReport, pc *PeerConnection) {
	t.Helper()

	for _, sender := range pc.GetSenders() {
		ssrc := sender.GetParameters().Encodings[0].SSRC
		matches := findOutboundRTPStatsBySSRC(report, ssrc)
		require.Len(t, matches, 1)

		outboundStats := matches[0]
		assert.Equal(t, StatsTypeOutboundRTP, outboundStats.Type)
		assert.Equal(t, sender.rtpTransceiver.Mid(), outboundStats.Mid)
		assert.Equal(t, "video", outboundStats.Kind)
		transportStats := getTransportStats(t, report, sender.Transport())
		assert.Equal(t, transportStats.ID, outboundStats.TransportID)
		codecStats, ok := report[outboundStats.CodecID].(CodecStats)
		require.True(t, ok)
		assert.Equal(t, MimeTypeVP8, codecStats.MimeType)
		assert.Equal(t, transportStats.ID, codecStats.TransportID)
		assert.Greater(t, outboundStats.PacketsSent, uint64(0))
		assert.Greater(t, outboundStats.BytesSent, uint64(0))
		assert.Greater(t, outboundStats.HeaderBytesSent, uint64(0))
	}
}

func signalPairForStats(pcOffer *PeerConnection, pcAnswer *PeerConnection) error {
	offerChan := make(chan SessionDescription)
	pcOffer.OnICECandidate(func(candidate *ICECandidate) {
		if candidate == nil {
			offerChan <- *pcOffer.PendingLocalDescription()
		}
	})

	offer, err := pcOffer.CreateOffer(nil)
	if err != nil {
		return err
	}
	if err := pcOffer.SetLocalDescription(offer); err != nil {
		return err
	}

	timeout := time.After(3 * time.Second)
	select {
	case <-timeout:
		return errReceiveOfferTimeout
	case offer := <-offerChan:
		if err := pcAnswer.SetRemoteDescription(offer); err != nil {
			return err
		}

		answer, err := pcAnswer.CreateAnswer(nil)
		if err != nil {
			return err
		}

		if err = pcAnswer.SetLocalDescription(answer); err != nil {
			return err
		}

		err = pcOffer.SetRemoteDescription(answer)
		if err != nil {
			return err
		}

		return nil
	}
}

func TestStatsConvertState(t *testing.T) {
	testCases := []struct {
		ice   ice.CandidatePairState
		stats StatsICECandidatePairState
	}{
		{
			ice.CandidatePairStateWaiting,
			StatsICECandidatePairStateWaiting,
		},
		{
			ice.CandidatePairStateInProgress,
			StatsICECandidatePairStateInProgress,
		},
		{
			ice.CandidatePairStateFailed,
			StatsICECandidatePairStateFailed,
		},
		{
			ice.CandidatePairStateSucceeded,
			StatsICECandidatePairStateSucceeded,
		},
	}

	s, err := toStatsICECandidatePairState(ice.CandidatePairState(42))

	assert.Error(t, err)
	assert.Equal(t, StatsICECandidatePairState("Unknown"), s)
	for i, testCase := range testCases {
		s, err := toStatsICECandidatePairState(testCase.ice)
		assert.NoError(t, err)
		assert.Equal(t, testCase.stats, s, "testCase: %d %v", i, testCase)
	}
}

func TestPeerConnection_GetStats(t *testing.T) { //nolint:cyclop // involves multiple branches and waits
	offerPC, answerPC, err := newPair()
	assert.NoError(t, err)
	defer closePairNow(t, offerPC, answerPC)

	track1, err := NewTrackLocalStaticSample(RTPCodecCapability{MimeType: MimeTypeVP8}, "video", "pion1")
	require.NoError(t, err)

	_, err = offerPC.AddTrack(track1)
	require.NoError(t, err)

	baseLineReportPCOffer := offerPC.GetStats()
	baseLineReportPCAnswer := answerPC.GetStats()

	connStatsOffer := getConnectionStats(t, baseLineReportPCOffer, offerPC)
	connStatsAnswer := getConnectionStats(t, baseLineReportPCAnswer, answerPC)

	for _, connStats := range []PeerConnectionStats{connStatsOffer, connStatsAnswer} {
		assert.Equal(t, uint32(0), connStats.DataChannelsOpened)
		assert.Equal(t, uint32(0), connStats.DataChannelsClosed)
		assert.Equal(t, uint32(0), connStats.DataChannelsRequested)
		assert.Equal(t, uint32(0), connStats.DataChannelsAccepted)
	}

	// Create a DC, open it and send a message
	offerDC, err := offerPC.CreateDataChannel("offerDC", nil)
	assert.NoError(t, err)

	msg := []byte("a classic test message")
	offerDC.OnOpen(func() {
		assert.NoError(t, offerDC.Send(msg))
	})

	messageReceived, answerDCMessageReceived := eventCountdown(1)

	answerDCChan := make(chan *DataChannel, 1)
	answerPC.OnDataChannel(func(d *DataChannel) {
		d.OnOpen(func() {
			answerDCChan <- d
		})
		d.OnMessage(func(DataChannelMessage) {
			messageReceived()
		})
	})

	// register OnTrack before we start signaling so we can safely wait for the first RTP packet.
	var gotFirstPacket atomic.Bool
	var once sync.Once
	answerPC.OnTrack(func(tr *TrackRemote, _ *RTPReceiver) {
		once.Do(func() {
			go func() {
				// read one RTP packet to ensure TrackRemote has been initialized.
				for {
					_, _, firstPacketErr := tr.ReadRTP()

					if firstPacketErr == nil {
						gotFirstPacket.Store(true)

						return
					}

					if errors.Is(firstPacketErr, io.EOF) || errors.Is(firstPacketErr, io.ErrClosedPipe) {
						return
					}
					// retry on transient errors
				}
			}()
		})
	})

	assert.NoError(t, signalPairForStats(offerPC, answerPC))
	waitWithTimeout(t, "the answer data channel message", answerDCMessageReceived)

	var answerDC *DataChannel
	select {
	case answerDC = <-answerDCChan:
	case <-time.After(5 * time.Second):
		require.FailNow(t, "timed out", "waiting for the answer data channel to open")
	}

	reportPCOffer := offerPC.GetStats()
	reportPCAnswer := answerPC.GetStats()

	connStatsOffer = getConnectionStats(t, reportPCOffer, offerPC)
	assert.Equal(t, uint32(1), connStatsOffer.DataChannelsOpened)
	assert.Equal(t, uint32(0), connStatsOffer.DataChannelsClosed)
	assert.Equal(t, uint32(1), connStatsOffer.DataChannelsRequested)
	assert.Equal(t, uint32(0), connStatsOffer.DataChannelsAccepted)
	dcStatsOffer := getDataChannelStats(t, reportPCOffer, offerDC)
	assert.Equal(t, DataChannelStateOpen, dcStatsOffer.State)
	assert.Equal(t, uint32(1), dcStatsOffer.MessagesSent)
	assert.Equal(t, uint64(len(msg)), dcStatsOffer.BytesSent)
	assert.NotEmpty(t, findLocalCandidateStats(reportPCOffer))
	assert.NotEmpty(t, findRemoteCandidateStats(reportPCOffer))
	assert.NotEmpty(t, findCandidatePairStats(t, reportPCOffer))

	connStatsAnswer = getConnectionStats(t, reportPCAnswer, answerPC)
	assert.Equal(t, uint32(1), connStatsAnswer.DataChannelsOpened)
	assert.Equal(t, uint32(0), connStatsAnswer.DataChannelsClosed)
	assert.Equal(t, uint32(0), connStatsAnswer.DataChannelsRequested)
	assert.Equal(t, uint32(1), connStatsAnswer.DataChannelsAccepted)
	dcStatsAnswer := getDataChannelStats(t, reportPCAnswer, answerDC)
	assert.Equal(t, DataChannelStateOpen, dcStatsAnswer.State)
	assert.Equal(t, uint32(1), dcStatsAnswer.MessagesReceived)
	assert.Equal(t, uint64(len(msg)), dcStatsAnswer.BytesReceived)
	assert.NotEmpty(t, findLocalCandidateStats(reportPCAnswer))
	assert.NotEmpty(t, findRemoteCandidateStats(reportPCAnswer))
	assert.NotEmpty(t, findCandidatePairStats(t, reportPCAnswer))

	inboundAnswer := findInboundRTPStats(reportPCAnswer)
	assert.NotEmpty(t, inboundAnswer)

	// Send a sample frame to generate RTP packets
	sample := media.Sample{
		Data:      []byte{0x00, 0x01, 0x02, 0x03, 0x04, 0x05},
		Duration:  time.Second / 30, // 30 FPS
		Timestamp: time.Now(),
	}
	assert.NoError(t, track1.WriteSample(sample))

	// Wait until the remote track has read one RTP packet (avoids racing GetStats with TrackRemote initialization).
	assert.Eventually(t, gotFirstPacket.Load, 2*time.Second, 10*time.Millisecond, "Expected to read an RTP packet")

	// Get fresh stats after sending the sample
	reportPCAnswer = answerPC.GetStats()

	assertInboundRTPStats(t, reportPCAnswer, answerPC)

	reportPCOffer = offerPC.GetStats()
	assertOutboundRTPStats(t, reportPCOffer, offerPC)
	assert.NoError(t, err)
	for _, report := range []StatsReport{reportPCOffer, reportPCAnswer} {
		codecs := 0
		for _, s := range report {
			if _, ok := s.(CodecStats); ok {
				codecs++
			}
		}
		assert.Equal(t, 1, codecs)
	}

	// Close answer DC now
	dcClosed, bothDCsClosed := eventCountdown(2)
	offerDC.OnClose(dcClosed)
	answerDC.OnClose(dcClosed)
	assert.NoError(t, answerDC.Close())
	waitWithTimeout(t, "both data channels to close", bothDCsClosed)

	reportPCOffer = offerPC.GetStats()
	reportPCAnswer = answerPC.GetStats()

	connStatsOffer = getConnectionStats(t, reportPCOffer, offerPC)
	assert.Equal(t, uint32(1), connStatsOffer.DataChannelsOpened)
	assert.Equal(t, uint32(1), connStatsOffer.DataChannelsClosed)
	assert.Equal(t, uint32(1), connStatsOffer.DataChannelsRequested)
	assert.Equal(t, uint32(0), connStatsOffer.DataChannelsAccepted)
	dcStatsOffer = getDataChannelStats(t, reportPCOffer, offerDC)
	assert.Equal(t, DataChannelStateClosed, dcStatsOffer.State)

	connStatsAnswer = getConnectionStats(t, reportPCAnswer, answerPC)
	assert.Equal(t, uint32(1), connStatsAnswer.DataChannelsOpened)
	assert.Equal(t, uint32(1), connStatsAnswer.DataChannelsClosed)
	assert.Equal(t, uint32(0), connStatsAnswer.DataChannelsRequested)
	assert.Equal(t, uint32(1), connStatsAnswer.DataChannelsAccepted)
	dcStatsAnswer = getDataChannelStats(t, reportPCAnswer, answerDC)
	assert.Equal(t, DataChannelStateClosed, dcStatsAnswer.State)

	answerTransportStats := getTransportStats(t, reportPCAnswer, answerPC.dtlsTransport)
	offerTransportStats := getTransportStats(t, reportPCOffer, offerPC.dtlsTransport)
	assert.GreaterOrEqual(t, offerTransportStats.BytesSent, answerTransportStats.BytesReceived)
	assert.GreaterOrEqual(t, answerTransportStats.BytesSent, offerTransportStats.BytesReceived)
	assert.Contains(t, reportPCOffer, offerTransportStats.SelectedCandidatePairID)
	assert.Contains(t, reportPCAnswer, answerTransportStats.SelectedCandidatePairID)
	assertRemoteCertificateStats(t, reportPCOffer, offerTransportStats, reportPCAnswer, answerTransportStats)
	assertRemoteCertificateStats(t, reportPCAnswer, answerTransportStats, reportPCOffer, offerTransportStats)

	answerSCTPTransportStats := getSctpTransportStats(t, reportPCAnswer)
	offerSCTPTransportStats := getSctpTransportStats(t, reportPCOffer)
	assert.GreaterOrEqual(t, offerSCTPTransportStats.BytesSent, answerSCTPTransportStats.BytesReceived)
	assert.GreaterOrEqual(t, answerSCTPTransportStats.BytesSent, offerSCTPTransportStats.BytesReceived)

	certificates := offerPC.configuration.Certificates

	for i := range certificates {
		assert.NotEmpty(t, getCertificateStats(t, reportPCOffer, &certificates[i]))
	}
}

func TestPeerConnection_GetStats_OnlyUsedCertificate(t *testing.T) {
	var certificates []Certificate
	for range 2 {
		key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		require.NoError(t, err)
		certificate, err := GenerateCertificate(key)
		require.NoError(t, err)
		certificates = append(certificates, *certificate)
	}

	offerPC, err := NewPeerConnection(Configuration{Certificates: certificates})
	require.NoError(t, err)
	answerPC, err := NewPeerConnection(Configuration{})
	require.NoError(t, err)
	defer closePairNow(t, offerPC, answerPC)

	report := offerPC.GetStats()
	transportStats := getTransportStats(t, report, offerPC.dtlsTransport)
	assert.Empty(t, transportStats.LocalCertificateID)
	assert.Empty(t, transportStats.RemoteCertificateID)
	_, ok := report.GetCertificateStats(&certificates[0])
	assert.False(t, ok)

	_, err = offerPC.CreateDataChannel("data", nil)
	require.NoError(t, err)
	offer, err := offerPC.CreateOffer(nil)
	require.NoError(t, err)
	offerGatheringComplete := GatheringCompletePromise(offerPC)
	require.NoError(t, offerPC.SetLocalDescription(offer))

	report = offerPC.GetStats()
	transportStats = getTransportStats(t, report, offerPC.dtlsTransport)
	assert.Equal(t, getCertificateStats(t, report, &certificates[0]).ID, transportStats.LocalCertificateID)
	assert.Empty(t, transportStats.RemoteCertificateID)
	_, ok = report.GetCertificateStats(&certificates[1])
	assert.False(t, ok)

	connected := untilConnectionState(PeerConnectionStateConnected, offerPC, answerPC)
	<-offerGatheringComplete
	require.NoError(t, answerPC.SetRemoteDescription(*offerPC.LocalDescription()))
	answer, err := answerPC.CreateAnswer(nil)
	require.NoError(t, err)
	answerGatheringComplete := GatheringCompletePromise(answerPC)
	require.NoError(t, answerPC.SetLocalDescription(answer))
	<-answerGatheringComplete
	require.NoError(t, offerPC.SetRemoteDescription(*answerPC.LocalDescription()))
	<-connected

	report = offerPC.GetStats()
	transportStats = getTransportStats(t, report, offerPC.dtlsTransport)
	assert.Equal(t, getCertificateStats(t, report, &certificates[0]).ID, transportStats.LocalCertificateID)
	assert.NotEmpty(t, transportStats.RemoteCertificateID)
	_, ok = report.GetCertificateStats(&certificates[1])
	assert.False(t, ok)
}

func TestPeerConnection_GetStats_Closed(t *testing.T) {
	pc, err := NewPeerConnection(Configuration{})
	assert.NoError(t, err)

	assert.NoError(t, pc.Close())

	pc.GetStats()
}

// GetStats on a closed PeerConnection must return the final values of the stats.
func TestPeerConnection_GetStats_RetainedAfterClose(t *testing.T) {
	offerPC, answerPC, router := createVNetPair(t, nil)
	t.Cleanup(func() { assert.NoError(t, router.Stop()) })
	t.Cleanup(func() { closePairNow(t, offerPC, answerPC) })

	track, err := NewTrackLocalStaticSample(RTPCodecCapability{MimeType: MimeTypeVP8}, "video", "pion")
	require.NoError(t, err)
	sender, err := offerPC.AddTrack(track)
	require.NoError(t, err)
	ssrc := sender.GetParameters().Encodings[0].SSRC

	onTrack := make(chan struct{})
	answerPC.OnTrack(func(remote *TrackRemote, _ *RTPReceiver) {
		if _, _, err := remote.ReadRTP(); err == nil {
			close(onTrack)
		}
	})
	require.NoError(t, signalPair(offerPC, answerPC))
	require.Eventually(t, func() bool {
		assert.NoError(t, track.WriteSample(media.Sample{Data: []byte{0x00}, Duration: 20 * time.Millisecond}))
		select {
		case <-onTrack:
		default:
			return false
		}
		report := answerPC.GetStats()
		inbound := findInboundRTPStatsBySSRC(report, ssrc)
		offerReport := offerPC.GetStats()
		outbound := findOutboundRTPStatsBySSRC(offerReport, ssrc)

		return len(inbound) == 1 && inbound[0].PacketsReceived > 0 &&
			len(outbound) == 1 && outbound[0].PacketsSent > 0 &&
			getSctpTransportStats(t, report).BytesReceived > 0 &&
			getSctpTransportStats(t, offerReport).Metadata != nil
	}, 10*time.Second, 20*time.Millisecond)

	closePairNow(t, offerPC, answerPC)

	report := answerPC.GetStats()
	var iceBytesReceived uint64
	for _, pair := range findCandidatePairStats(t, report) {
		iceBytesReceived += pair.BytesReceived
	}
	assert.Positive(t, iceBytesReceived)
	assert.NotEmpty(t, findLocalCandidateStats(report))
	assert.NotEmpty(t, findRemoteCandidateStats(report))

	inbound := findInboundRTPStatsBySSRC(report, ssrc)
	require.Len(t, inbound, 1)
	assert.Positive(t, inbound[0].PacketsReceived)
	offerReport := offerPC.GetStats()
	outbound := findOutboundRTPStatsBySSRC(offerReport, ssrc)
	require.Len(t, outbound, 1)
	assert.Positive(t, outbound[0].PacketsSent)

	assert.Positive(t, getSctpTransportStats(t, report).BytesReceived)
	sctpStats := getSctpTransportStats(t, offerReport)
	require.NotNil(t, sctpStats.Metadata)
	metadata := *sctpStats.Metadata
	sctpStats.Metadata.MessageInterleavingEnabled = !metadata.MessageInterleavingEnabled
	offerReport = offerPC.GetStats()
	assert.Equal(t, &metadata, getSctpTransportStats(t, offerReport).Metadata)
	assert.Equal(t, inbound, findInboundRTPStatsBySSRC(answerPC.GetStats(), ssrc))
	assert.Equal(t, outbound, findOutboundRTPStatsBySSRC(offerReport, ssrc))
}

func TestUnmarshalStatsJSON_TypeFieldUnmarshalError(t *testing.T) {
	input := []byte(`{"type":123}`)

	_, err := UnmarshalStatsJSON(input)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "unmarshal json type:")
}

func TestUnmarshalStatsJSON_SCTPTransport(t *testing.T) {
	input := []byte(`{
		"timestamp": 1689668364374.479,
		"type": "sctp-transport",
		"id": "SCTP1",
		"transportId": "T01",
		"smoothedRoundTripTime": 0.123,
		"congestionWindow": 512,
		"receiverWindow": 2048,
		"mtu": 1200,
		"unackData": 7,
		"metadata": {
			"messageInterleavingEnabled": true,
			"partialReliabilityMode": "i-forward-tsn",
			"zeroChecksumSendingEnabled": true,
			"zeroChecksumReceivingEnabled": true
		},
		"bytesSent": 12345,
		"bytesReceived": 67890
	}`)

	s, err := UnmarshalStatsJSON(input)
	require.NoError(t, err)

	st, ok := s.(SCTPTransportStats)
	require.True(t, ok, "expected SCTPTransportStats")
	assert.Equal(t, StatsTypeSCTPTransport, st.Type)
	assert.Equal(t, "SCTP1", st.ID)
	assert.Equal(t, "T01", st.TransportID)
	assert.InDelta(t, 0.123, st.SmoothedRoundTripTime, 1e-9)
	assert.EqualValues(t, 512, st.CongestionWindow)
	assert.EqualValues(t, 2048, st.ReceiverWindow)
	assert.EqualValues(t, 1200, st.MTU)
	assert.EqualValues(t, 7, st.UNACKData)
	require.NotNil(t, st.Metadata)
	assert.Equal(t, &SCTPTransportMetadata{MessageInterleavingEnabled: true, PartialReliabilityMode: SCTPTransportPartialReliabilityModeIForwardTSN, ZeroChecksumSendingEnabled: true, ZeroChecksumReceivingEnabled: true}, st.Metadata)
	assert.EqualValues(t, 12345, st.BytesSent)
	assert.EqualValues(t, 67890, st.BytesReceived)
}

func TestUnmarshalStatsJSON_UnknownType(t *testing.T) {
	input := []byte(`{"type":"def-not-a-real-type"}`)

	_, err := UnmarshalStatsJSON(input)
	require.Error(t, err)
	assert.ErrorIs(t, err, ErrUnknownType)
}

func TestUnmarshalCodecStats_ErrorWrap(t *testing.T) {
	bad := []byte(`{"payloadType":"not-a-number"}`)

	_, err := unmarshalCodecStats(bad)
	require.Error(t, err)

	assert.ErrorContains(t, err, "unmarshal codec stats:")

	var ute *json.UnmarshalTypeError
	assert.True(t, errors.As(err, &ute), "expected underlying error to be *json.UnmarshalTypeError")
}

func TestUnmarshalInboundRTPStreamStats_ErrorWrap(t *testing.T) {
	bad := []byte(`{"packetsReceived":"not-a-number"}`)

	_, err := unmarshalInboundRTPStreamStats(bad)
	require.Error(t, err)

	assert.ErrorContains(t, err, "unmarshal inbound rtp stream stats:")

	var ute *json.UnmarshalTypeError
	assert.True(t, errors.As(err, &ute), "expected underlying error to be *json.UnmarshalTypeError")
}

func TestUnmarshalOutboundRTPStreamStats_ErrorWrap(t *testing.T) {
	bad := []byte(`{"packetsSent":"oops"}`)

	_, err := unmarshalOutboundRTPStreamStats(bad)
	require.Error(t, err)

	assert.ErrorContains(t, err, "unmarshal outbound rtp stream stats:")

	var ute *json.UnmarshalTypeError
	assert.True(t, errors.As(err, &ute), "expected underlying error to be *json.UnmarshalTypeError")
}

func TestUnmarshalRemoteInboundRTPStreamStats_ErrorWrap(t *testing.T) {
	bad := []byte(`{"packetsReceived":"nope"}`)

	_, err := unmarshalRemoteInboundRTPStreamStats(bad)
	require.Error(t, err)

	assert.ErrorContains(t, err, "unmarshal remote inbound rtp stream stats:")

	var ute *json.UnmarshalTypeError
	assert.True(t, errors.As(err, &ute), "expected underlying error to be *json.UnmarshalTypeError")
}

func TestUnmarshalRemoteOutboundRTPStreamStats_ErrorWrap(t *testing.T) {
	bad := []byte(`{"packetsSent":"nope"}`)

	_, err := unmarshalRemoteOutboundRTPStreamStats(bad)
	require.Error(t, err)

	assert.ErrorContains(t, err, "unmarshal remote outbound rtp stream stats:")

	var ute *json.UnmarshalTypeError
	assert.True(t, errors.As(err, &ute), "expected underlying error to be *json.UnmarshalTypeError")
}

func TestUnmarshalMediaSourceStats_ErrorPaths(t *testing.T) {
	t.Run("error unmarshalling kind holder", func(t *testing.T) {
		bad := []byte(`{"kind":123}`)
		_, err := unmarshalMediaSourceStats(bad)
		require.Error(t, err)
		assert.ErrorContains(t, err, "unmarshal json kind:")

		var ute *json.UnmarshalTypeError
		assert.True(t, errors.As(err, &ute), "expected underlying *json.UnmarshalTypeError")
	})

	t.Run("error unmarshalling audio source stats", func(t *testing.T) {
		bad := []byte(`{"type":"media-source","kind":"audio","audioLevel":"oops"}`)
		_, err := unmarshalMediaSourceStats(bad)
		require.Error(t, err)
		assert.ErrorContains(t, err, "unmarshal audio source stats:")

		var ute *json.UnmarshalTypeError
		assert.True(t, errors.As(err, &ute), "expected underlying *json.UnmarshalTypeError")
	})

	t.Run("error unmarshalling video source stats", func(t *testing.T) {
		bad := []byte(`{"type":"media-source","kind":"video","width":"oops"}`)
		_, err := unmarshalMediaSourceStats(bad)
		require.Error(t, err)
		assert.ErrorContains(t, err, "unmarshal video source stats:")

		var ute *json.UnmarshalTypeError
		assert.True(t, errors.As(err, &ute), "expected underlying *json.UnmarshalTypeError")
	})

	t.Run("unknown kind default case", func(t *testing.T) {
		bad := []byte(`{"type":"media-source","kind":"banana"}`)
		_, err := unmarshalMediaSourceStats(bad)
		require.Error(t, err)
		assert.ErrorContains(t, err, "kind:")
		assert.True(t, errors.Is(err, ErrUnknownType), "expected ErrUnknownType")
	})
}

func TestUnmarshalMediaPlayoutStats_Error(t *testing.T) {
	badJSON := []byte(`{
		"type": "media-playout",
		"id": "AP",
		"kind": "audio",
		"timestamp": "not-a-number"
	}`)

	s, err := unmarshalMediaPlayoutStats(badJSON)
	require.Error(t, err)
	assert.Nil(t, s)
	assert.Contains(t, err.Error(), "unmarshal audio playout stats")
}

func TestUnmarshalPeerConnectionStats_Error(t *testing.T) {
	bad := []byte(`{
		"type": "peer-connection",
		"id": "P",
		"timestamp": "not-a-number"
	}`)

	got, err := unmarshalPeerConnectionStats(bad)
	require.Error(t, err)
	assert.Equal(t, PeerConnectionStats{}, got, "should return zero value on error")
	assert.Contains(t, err.Error(), "unmarshal pc stats")
}

func TestUnmarshalDataChannelStats_Error(t *testing.T) {
	bad := []byte(`{
		"type": "data-channel",
		"id": "D1",
		"timestamp": "not-a-number"
	}`)

	got, err := unmarshalDataChannelStats(bad)
	require.Error(t, err)
	assert.Equal(t, DataChannelStats{}, got, "should return zero value on error")
	assert.Contains(t, err.Error(), "unmarshal data channel stats")
}

func TestUnmarshalTransportStats_Error(t *testing.T) {
	payload := []byte(`{"timestamp":"oops"}`)

	s, err := unmarshalTransportStats(payload)
	require.Error(t, err)
	assert.Equal(t, TransportStats{}, s)
	assert.Contains(t, err.Error(), "unmarshal transport stats:")

	var ute *json.UnmarshalTypeError
	assert.ErrorAs(t, err, &ute)
}

func TestToICECandidatePairStats_InvalidState(t *testing.T) {
	bogus := ice.CandidatePairState(255)

	in := ice.CandidatePairStats{
		State: bogus,
	}

	out, err := toICECandidatePairStats(in)
	require.Error(t, err)
	assert.Equal(t, ICECandidatePairStats{}, out)

	assert.Contains(t, err.Error(), bogus.String())
}

func TestUnmarshalICECandidatePairStats_Error(t *testing.T) {
	bad := []byte(`{"timestamp":"not-a-number"}`)

	got, err := unmarshalICECandidatePairStats(bad)
	require.Error(t, err)
	assert.Equal(t, ICECandidatePairStats{}, got)

	assert.Contains(t, err.Error(), "unmarshal ice candidate pair stats")

	var ute *json.UnmarshalTypeError
	assert.ErrorAs(t, err, &ute)
}

func TestUnmarshalICECandidateStats_Error(t *testing.T) {
	bad := []byte(`{"timestamp":"not-a-number"}`)

	got, err := unmarshalICECandidateStats(bad)
	require.Error(t, err)
	assert.Equal(t, ICECandidateStats{}, got)

	assert.Contains(t, err.Error(), "unmarshal ice candidate stats")

	var ute *json.UnmarshalTypeError
	assert.ErrorAs(t, err, &ute)
}

func TestUnmarshalCertificateStats_Error(t *testing.T) {
	bad := []byte(`{"timestamp":"not-a-number"}`)

	got, err := unmarshalCertificateStats(bad)
	require.Error(t, err)
	assert.Equal(t, CertificateStats{}, got)

	assert.Contains(t, err.Error(), "unmarshal certificate stats")

	var ute *json.UnmarshalTypeError
	assert.ErrorAs(t, err, &ute)
}

func TestUnmarshalSCTPTransportStats_Success(t *testing.T) {
	good := []byte(`{
		"timestamp": 1234,
		"type": "sctp-transport",
		"id": "SCTP1",
		"transportId": "T01",
		"smoothedRoundTripTime": 0.123,
		"congestionWindow": 512,
		"receiverWindow": 1024,
		"mtu": 1200,
		"unackData": 3,
		"metadata": {
			"messageInterleavingEnabled": true,
			"partialReliabilityMode": "i-forward-tsn",
			"zeroChecksumSendingEnabled": true,
			"zeroChecksumReceivingEnabled": true
		},
		"bytesSent": 1000,
		"bytesReceived": 2000
	}`)

	got, err := unmarshalSCTPTransportStats(good)
	require.NoError(t, err)

	assert.Equal(t, StatsTimestamp(1234), got.Timestamp)
	assert.Equal(t, StatsTypeSCTPTransport, got.Type)
	assert.Equal(t, "SCTP1", got.ID)
	assert.Equal(t, "T01", got.TransportID)
	assert.InDelta(t, 0.123, got.SmoothedRoundTripTime, 1e-9)
	assert.Equal(t, uint32(512), got.CongestionWindow)
	assert.Equal(t, uint32(1024), got.ReceiverWindow)
	assert.Equal(t, uint32(1200), got.MTU)
	assert.Equal(t, uint32(3), got.UNACKData)
	require.NotNil(t, got.Metadata)
	assert.Equal(t, &SCTPTransportMetadata{MessageInterleavingEnabled: true, PartialReliabilityMode: SCTPTransportPartialReliabilityModeIForwardTSN, ZeroChecksumSendingEnabled: true, ZeroChecksumReceivingEnabled: true}, got.Metadata)
	assert.Equal(t, uint64(1000), got.BytesSent)
	assert.Equal(t, uint64(2000), got.BytesReceived)
}

func TestUnmarshalSCTPTransportStats_Error(t *testing.T) {
	bad := []byte(`{"bytesReceived":"oops"}`)

	got, err := unmarshalSCTPTransportStats(bad)
	require.Error(t, err)
	assert.Equal(t, SCTPTransportStats{}, got)

	assert.Contains(t, err.Error(), "unmarshal sctp transport stats")

	var ute *json.UnmarshalTypeError
	assert.ErrorAs(t, err, &ute)
}

func TestStatsReport_GetConnectionStats_MissingEntry(t *testing.T) {
	conn := &PeerConnection{}
	conn.ID()

	r := StatsReport{}
	got, ok := r.GetConnectionStats(conn)

	assert.False(t, ok)
	assert.Equal(t, PeerConnectionStats{}, got)
}

func TestStatsReport_GetConnectionStats_WrongType(t *testing.T) {
	conn := &PeerConnection{}
	id := conn.ID()

	r := StatsReport{
		id: DataChannelStats{ID: "not-a-pc-stats"},
	}

	got, ok := r.GetConnectionStats(conn)

	assert.False(t, ok)
	assert.Equal(t, PeerConnectionStats{}, got)
}

func TestStatsReport_GetConnectionStats_Success(t *testing.T) {
	conn := &PeerConnection{}
	id := conn.ID()

	want := PeerConnectionStats{
		ID:        id,
		Type:      StatsTypePeerConnection,
		Timestamp: 1234,
	}

	r := StatsReport{
		id: want,
	}

	got, ok := r.GetConnectionStats(conn)

	require.True(t, ok)
	assert.Equal(t, want, got)
}

func TestStatsReport_GetDataChannelStats_MissingEntry(t *testing.T) {
	dc := &DataChannel{}
	dc.getStatsID()

	r := StatsReport{} // empty -> triggers first `if !ok`
	got, ok := r.GetDataChannelStats(dc)

	assert.False(t, ok)
	assert.Equal(t, DataChannelStats{}, got)
}

func TestStatsReport_GetDataChannelStats_WrongType(t *testing.T) {
	dc := &DataChannel{}
	id := dc.getStatsID()

	// Put a different Stats type under the correct key to fail type assertion
	r := StatsReport{
		id: PeerConnectionStats{ID: "not-a-dc-stats"},
	}

	got, ok := r.GetDataChannelStats(dc)

	assert.False(t, ok)                      // triggers second `if !ok` (type assertion fails)
	assert.Equal(t, DataChannelStats{}, got) // zero value on failure
}

func TestStatsReport_GetDataChannelStats_Success(t *testing.T) {
	dc := &DataChannel{}
	id := dc.getStatsID()

	want := DataChannelStats{
		ID:                    id,
		Type:                  StatsTypeDataChannel,
		Timestamp:             1234,
		Label:                 "chat",
		Protocol:              "json",
		DataChannelIdentifier: 7,
		State:                 DataChannelStateOpen,
		MessagesSent:          10,
		BytesSent:             100,
		MessagesReceived:      12,
		BytesReceived:         120,
	}

	r := StatsReport{
		id: want,
	}

	got, ok := r.GetDataChannelStats(dc)

	require.True(t, ok)
	assert.Equal(t, want, got)
}

func TestStatsReport_GetICECandidateStats_MissingEntry(t *testing.T) {
	c := &ICECandidate{statsID: "C1"}
	r := StatsReport{}

	got, ok := r.GetICECandidateStats(c)

	assert.False(t, ok)
	assert.Equal(t, ICECandidateStats{}, got)
}

func TestStatsReport_GetICECandidateStats_WrongType(t *testing.T) {
	c := &ICECandidate{statsID: "C2"}

	r := StatsReport{
		"C2": PeerConnectionStats{ID: "not-candidate"},
	}

	got, ok := r.GetICECandidateStats(c)

	assert.False(t, ok)
	assert.Equal(t, ICECandidateStats{}, got)
}

func TestStatsReport_GetICECandidateStats_Success(t *testing.T) {
	statsID := "C3"
	c := &ICECandidate{statsID: statsID}

	want := ICECandidateStats{
		ID:   statsID,
		Type: StatsTypeLocalCandidate,
	}

	r := StatsReport{
		statsID: want,
	}

	got, ok := r.GetICECandidateStats(c)

	require.True(t, ok)
	assert.Equal(t, want, got)
}

func TestStatsReport_GetICECandidatePairStats_MissingEntry(t *testing.T) {
	pair := &ICECandidatePair{statsID: "CP1"}
	r := StatsReport{}

	got, ok := r.GetICECandidatePairStats(pair)

	assert.False(t, ok)
	assert.Equal(t, ICECandidatePairStats{}, got)
}

func TestStatsReport_GetICECandidatePairStats_WrongType(t *testing.T) {
	pair := &ICECandidatePair{statsID: "CP2"}

	r := StatsReport{
		"CP2": PeerConnectionStats{ID: "not-candidate-pair"},
	}

	got, ok := r.GetICECandidatePairStats(pair)

	assert.False(t, ok)
	assert.Equal(t, ICECandidatePairStats{}, got)
}

func TestStatsReport_GetICECandidatePairStats_Success(t *testing.T) {
	statsID := "CP3"
	pair := &ICECandidatePair{statsID: statsID}

	want := ICECandidatePairStats{
		ID:   statsID,
		Type: StatsTypeCandidatePair,
	}

	r := StatsReport{
		statsID: want,
	}

	got, ok := r.GetICECandidatePairStats(pair)

	require.True(t, ok)
	assert.Equal(t, want, got)
}

func newTestCertificate(t *testing.T) (*Certificate, string) {
	t.Helper()

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	cert, err := GenerateCertificate(key)
	require.NoError(t, err)
	stats, err := newCertificateStats(cert.x509Cert)
	require.NoError(t, err)

	return cert, stats.ID
}

func TestStatsReport_GetCertificateStats_MissingEntry(t *testing.T) {
	cert, _ := newTestCertificate(t)
	r := StatsReport{}

	got, ok := r.GetCertificateStats(cert)

	assert.False(t, ok)
	assert.Equal(t, CertificateStats{}, got)
}

func TestStatsReport_GetCertificateStats_WrongType(t *testing.T) {
	cert, statsID := newTestCertificate(t)

	r := StatsReport{
		statsID: PeerConnectionStats{ID: "not-certificate"},
	}

	got, ok := r.GetCertificateStats(cert)

	assert.False(t, ok)
	assert.Equal(t, CertificateStats{}, got)
}

func TestStatsReport_GetCertificateStats_Success(t *testing.T) {
	cert, statsID := newTestCertificate(t)

	want := CertificateStats{
		ID:   statsID,
		Type: StatsTypeCertificate,
	}

	r := StatsReport{
		statsID: want,
	}

	got, ok := r.GetCertificateStats(cert)

	require.True(t, ok)
	assert.Equal(t, want, got)
}

func TestDefaultAudioPlayoutStatsProvider_AccumulateSnapshot(t *testing.T) {
	provider := NewAudioPlayoutStatsProvider("media-playout-1001")

	sampleRate := uint32(48000)
	now := time.Unix(1710000000, 500*int64(time.Millisecond))
	samplesPerBatch := 960 * 2
	batches := []struct {
		delay       time.Duration
		synthesized bool
	}{
		{20 * time.Millisecond, true},
		{25 * time.Millisecond, true},
		{25 * time.Millisecond, false},
	}

	for _, batch := range batches {
		provider.Accumulate(samplesPerBatch, sampleRate, batch.delay, batch.synthesized)
	}

	stats, ok := provider.Snapshot(now)
	require.True(t, ok)

	assert.Equal(t, StatsTypeMediaPlayout, stats.Type)
	assert.Equal(t, "media-playout-1001", stats.ID)
	assert.Equal(t, string(MediaKindAudio), stats.Kind)
	assert.Equal(t, statsTimestampFrom(now), stats.Timestamp)

	samplesPerBatchU64 := uint64(samplesPerBatch) //#nosec G115 -- samplesPerBatch is a small test value
	expectedSamples := samplesPerBatchU64 * uint64(len(batches))
	assert.Equal(t, expectedSamples, stats.TotalSamplesCount)

	expectedDuration := float64(expectedSamples) / float64(sampleRate)
	assert.Equal(t, expectedDuration, stats.TotalSamplesDuration)

	synthesizedDuration := float64(samplesPerBatch*2) / float64(sampleRate)
	assert.Equal(t, synthesizedDuration, stats.SynthesizedSamplesDuration)
	assert.EqualValues(t, 1, stats.SynthesizedSamplesEvents)

	totalDelay := 0.0
	for _, batch := range batches {
		totalDelay += batch.delay.Seconds() * float64(samplesPerBatch)
	}
	assert.Equal(t, totalDelay, stats.TotalPlayoutDelay)
}

func TestDefaultAudioPlayoutStatsProvider_AddRemoveTrack(t *testing.T) {
	receiver := &RTPReceiver{closedChan: make(chan struct{})}
	track := newTrackRemote(RTPCodecTypeAudio, 1234, 0, "", receiver)
	samplesPerBatch := 960

	provider := NewAudioPlayoutStatsProvider("media-playout-device-1")

	err := provider.AddTrack(track)
	require.NoError(t, err)
	defer provider.RemoveTrack(track)

	provider.Accumulate(samplesPerBatch, 48000, 10*time.Millisecond, false)
	stats := track.pullAudioPlayoutStats(time.Now())
	require.Len(t, stats, 1)
	assert.Equal(t, "media-playout-device-1", stats[0].ID)
	assert.EqualValues(t, samplesPerBatch, stats[0].TotalSamplesCount)

	provider.RemoveTrack(track)
	stats = track.pullAudioPlayoutStats(time.Now())
	require.Empty(t, stats)
}

func TestDefaultAudioPlayoutStatsProvider_MultipleProviders(t *testing.T) {
	receiver := &RTPReceiver{closedChan: make(chan struct{})}
	track := newTrackRemote(RTPCodecTypeAudio, 5555, 0, "", receiver)
	samplesPerBatch := 960

	provider1 := NewAudioPlayoutStatsProvider("media-playout-speaker")
	provider2 := NewAudioPlayoutStatsProvider("media-playout-headphones")

	err := provider1.AddTrack(track)
	require.NoError(t, err)
	defer provider1.RemoveTrack(track)

	err = provider2.AddTrack(track)
	require.NoError(t, err)
	defer provider2.RemoveTrack(track)

	provider1.Accumulate(samplesPerBatch, 48000, 10*time.Millisecond, false)
	provider2.Accumulate(samplesPerBatch*2, 48000, 15*time.Millisecond, false)

	stats := track.pullAudioPlayoutStats(time.Now())
	require.Len(t, stats, 2)

	ids := []string{stats[0].ID, stats[1].ID}
	assert.Contains(t, ids, "media-playout-speaker")
	assert.Contains(t, ids, "media-playout-headphones")
}

func TestStatsReport_DataChannelsHaveDistinctStableIDs(t *testing.T) {
	pc, err := NewPeerConnection(Configuration{})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, pc.Close()) })

	channels := make([]*DataChannel, 128)
	for i := range channels {
		channels[i], err = pc.CreateDataChannel(fmt.Sprintf("channel-%d", i), nil)
		require.NoError(t, err)
	}
	first := pc.GetStats()
	second := pc.GetStats()
	ids := make(map[string]bool)
	for _, channel := range channels {
		stats, ok := first.GetDataChannelStats(channel)
		require.True(t, ok)
		require.Equal(t, channel.Label(), stats.Label)
		require.False(t, ids[stats.ID], "duplicate data-channel stats ID")
		ids[stats.ID] = true
		current, ok := second.GetDataChannelStats(channel)
		require.True(t, ok)
		require.Equal(t, stats.ID, current.ID)
	}
}

func TestPeerConnection_GetStats_RemoteRTPStreamStats(t *testing.T) {
	offerPC, answerPC, err := newPair()
	require.NoError(t, err)
	defer closePairNow(t, offerPC, answerPC)

	track, err := NewTrackLocalStaticSample(RTPCodecCapability{MimeType: MimeTypeVP8}, "video", "pion")
	require.NoError(t, err)
	sender, err := offerPC.AddTrack(track)
	require.NoError(t, err)

	go func() {
		for {
			if _, _, readErr := sender.ReadRTCP(); readErr != nil {
				return
			}
		}
	}()
	answerPC.OnTrack(func(track *TrackRemote, receiver *RTPReceiver) {
		go func() {
			for {
				if _, _, readErr := receiver.ReadRTCP(); readErr != nil {
					return
				}
			}
		}()
		for {
			if _, _, readErr := track.ReadRTP(); readErr != nil {
				return
			}
		}
	})

	require.NoError(t, signalPairForStats(offerPC, answerPC))

	ssrc := sender.GetParameters().Encodings[0].SSRC
	var outbound OutboundRTPStreamStats
	var inbound InboundRTPStreamStats
	var offerReport, answerReport StatsReport
	require.Eventually(t, func() bool {
		assert.NoError(t, track.WriteSample(media.Sample{Data: []byte{0x00}, Duration: time.Second / 30}))

		offerReport, answerReport = offerPC.GetStats(), answerPC.GetStats()
		outbounds := findOutboundRTPStatsBySSRC(offerReport, ssrc)
		inbounds := findInboundRTPStatsBySSRC(answerReport, ssrc)
		if len(outbounds) != 1 || len(inbounds) != 1 {
			return false
		}
		outbound, inbound = outbounds[0], inbounds[0]

		return outbound.RemoteID != "" && inbound.RemoteID != ""
	}, 10*time.Second, 20*time.Millisecond)

	remoteInbound, ok := offerReport[outbound.RemoteID].(RemoteInboundRTPStreamStats)
	require.True(t, ok)
	assert.Equal(t, StatsTypeRemoteInboundRTP, remoteInbound.Type)
	assert.Equal(t, ssrc, remoteInbound.SSRC)
	assert.Equal(t, outbound.ID, remoteInbound.LocalID)
	assert.Equal(t, outbound.TransportID, remoteInbound.TransportID)
	assert.NotZero(t, remoteInbound.PacketsReceived)

	remoteOutbound, ok := answerReport[inbound.RemoteID].(RemoteOutboundRTPStreamStats)
	require.True(t, ok)
	assert.Equal(t, StatsTypeRemoteOutboundRTP, remoteOutbound.Type)
	assert.Equal(t, ssrc, remoteOutbound.SSRC)
	assert.Equal(t, inbound.ID, remoteOutbound.LocalID)
	assert.Equal(t, inbound.TransportID, remoteOutbound.TransportID)
	assert.NotZero(t, remoteOutbound.ReportsSent)
	assert.NotZero(t, remoteOutbound.PacketsSent)
}

func TestPeerConnection_GetStats_WhileConnecting(t *testing.T) {
	offerPC, answerPC, err := newPair()
	require.NoError(t, err)
	defer closePairNow(t, offerPC, answerPC)

	done := make(chan struct{})
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		for {
			select {
			case <-done:
				return
			default:
				offerPC.GetStats()
				answerPC.GetStats()
			}
		}
	}()

	connected := untilConnectionState(PeerConnectionStateConnected, offerPC, answerPC)
	require.NoError(t, signalPair(offerPC, answerPC))
	<-connected
	close(done)
	<-stopped
}

func assertStatsReferencesResolve(t *testing.T, report StatsReport) {
	t.Helper()

	for id, stat := range report {
		raw, err := json.Marshal(stat)
		require.NoError(t, err)

		var members map[string]any
		require.NoError(t, json.Unmarshal(raw, &members))

		for key, value := range members {
			switch {
			case strings.HasSuffix(key, "Ids"):
				ids, ok := value.([]any)
				if !assert.Truef(t, ok, "%s.%s is not a list", id, key) {
					continue
				}
				for _, ref := range ids {
					refID, _ := ref.(string)
					_, found := report[refID]
					assert.Truef(t, found, "%s.%s entry %q can be resolved", id, key, refID)
				}
			case strings.HasSuffix(key, "Id"):
				refID, _ := value.(string)
				_, found := report[refID]
				assert.Truef(t, found, "%s.%s %q can be resolved", id, key, refID)
			}
		}
	}
}

// https://github.com/web-platform-tests/wpt/blob/master/webrtc-stats/supported-stats.https.html
func TestPeerConnection_GetStats_ReferencesResolve(t *testing.T) {
	offerPC, answerPC, err := newPair()
	require.NoError(t, err)
	defer closePairNow(t, offerPC, answerPC)

	var tracks []*TrackLocalStaticSample
	for _, pc := range []*PeerConnection{offerPC, answerPC} {
		for _, codec := range []RTPCodecCapability{{MimeType: MimeTypeVP8}, {MimeType: MimeTypeOpus}} {
			track, trackErr := NewTrackLocalStaticSample(codec, "track", "pion")
			require.NoError(t, trackErr)
			_, err = pc.AddTrack(track)
			require.NoError(t, err)
			tracks = append(tracks, track)
		}
	}

	_, err = offerPC.CreateDataChannel("dc", nil)
	require.NoError(t, err)

	var received atomic.Int64
	for _, pc := range []*PeerConnection{offerPC, answerPC} {
		pc.OnTrack(func(track *TrackRemote, _ *RTPReceiver) {
			if _, _, readErr := track.ReadRTP(); readErr == nil {
				received.Add(1)
			}
		})
	}

	require.NoError(t, signalPairForStats(offerPC, answerPC))

	assert.Eventually(t, func() bool {
		for _, track := range tracks {
			assert.NoError(t, track.WriteSample(media.Sample{Data: []byte{0x00}, Duration: time.Second / 30}))
		}

		return received.Load() == int64(len(tracks))
	}, 5*time.Second, 20*time.Millisecond)

	assertStatsReferencesResolve(t, offerPC.GetStats())
	assertStatsReferencesResolve(t, answerPC.GetStats())
}
