// SPDX-FileCopyrightText: 2026 The Pion community <https://pion.ly>
// SPDX-License-Identifier: MIT

//go:build !js && !linux && !darwin

package webrtc

import "github.com/pion/transport/v5"

func (p *packetPriority) network() (transport.Net, error) {
	return nil, nil //nolint:nilnil // Leave the default ICE network in place.
}
