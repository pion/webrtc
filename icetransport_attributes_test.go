// SPDX-FileCopyrightText: 2026 The Pion community <https://pion.ly>
// SPDX-License-Identifier: MIT

//go:build !js

package webrtc

import (
	"testing"
	"time"

	"github.com/pion/logging"
	"github.com/pion/transport/v5/packetio"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Packets that arrive before their endpoint exists must keep their attributes.
func TestICETransportPendingPacketAttributes(t *testing.T) {
	transport := NewICETransport(nil, logging.NewDefaultLoggerFactory())
	arrival := time.Now()
	packet := []byte{128, 96, 0, 1}
	attrs := packetio.Attributes{{Key: arrivalTimeKey{}, Value: arrival}}

	transport.dispatchPacket(packet, attrs)
	clear(packet)
	clear(attrs)

	endpoint := transport.newEndpoint(iceEndpointSRTP)
	defer func() { assert.NoError(t, endpoint.Close()) }()
	buffer := make([]byte, 1500)
	n, got, err := endpoint.ReadWithAttributes(buffer, nil)
	require.NoError(t, err)
	assert.Equal(t, []byte{128, 96, 0, 1}, buffer[:n])
	assert.Equal(t, arrival, got.Get(arrivalTimeKey{}))
}
