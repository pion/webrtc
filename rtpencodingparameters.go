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

	// NetworkPriority overrides Priority for DSCP marking only. On native Go,
	// request a non-default marking before ICE agent creation.
	// Marking is best effort on direct Linux and Darwin UDP sockets. Custom
	// networks, shared UDP muxes, TCP and TURN keep their own socket policy.
	NetworkPriority PriorityType `json:"networkPriority,omitempty"`
}
