// SPDX-FileCopyrightText: 2026 The Pion community <https://pion.ly>
// SPDX-License-Identifier: MIT

package webrtc

// RTPEncodingParameters provides information relating to both encoding and decoding.
// This is a subset of the RFC since Pion WebRTC doesn't implement encoding itself
// http://draft.ortc.org/#dom-rtcrtpencodingparameters
type RTPEncodingParameters struct {
	RTPCodingParameters

	// Priority controls the relative share of concurrent RTP writes. The first
	// encoding sets the sender's priority. The default is PriorityTypeLow.
	Priority PriorityType `json:"priority,omitempty"`

	// NetworkPriority overrides Priority for DSCP marking only. Native Go
	// keeps media unmarked until RTPSender.ProbeNetworkPriority succeeds
	// and congestion feedback confirms delivery on the current ICE path.
	NetworkPriority PriorityType `json:"networkPriority,omitempty"`
}
