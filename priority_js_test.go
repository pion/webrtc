// SPDX-FileCopyrightText: 2026 The Pion community <https://pion.ly>
// SPDX-License-Identifier: MIT

package webrtc

import (
	"syscall/js"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestPriorityJS(t *testing.T) {
	priority := PriorityTypeVeryLow
	options := dataChannelInitToValue(&DataChannelInit{Priority: &priority})
	require.Equal(t, "very-low", options.Get("priority").String())
	require.Equal(t, priority, (&DataChannel{underlying: options}).Priority())
	require.Equal(t, PriorityTypeLow, (&DataChannel{underlying: js.ValueOf(map[string]any{})}).Priority())

	params := rtpTransceiverInitInitToValue(RTPTransceiverInit{
		Direction: RTPTransceiverDirectionSendonly,
		SendEncodings: []RTPEncodingParameters{
			{RTPCodingParameters: RTPCodingParameters{RID: "f"}, Priority: PriorityTypeMedium, NetworkPriority: PriorityTypeHigh},
			{RTPCodingParameters: RTPCodingParameters{RID: "h"}, Priority: PriorityTypeLow},
		},
	}).Get("sendEncodings")
	require.Equal(t, 2, params.Length())
	require.Equal(t, "f", params.Index(0).Get("rid").String())
	require.Equal(t, "medium", params.Index(0).Get("priority").String())
	require.Equal(t, "high", params.Index(0).Get("networkPriority").String())
	require.True(t, params.Index(1).Get("networkPriority").IsUndefined())
	require.True(t, rtpTransceiverInitInitToValue(RTPTransceiverInit{}).Get("sendEncodings").IsUndefined())
}
