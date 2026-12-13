// SPDX-FileCopyrightText: 2026 The Pion community <https://pion.ly>
// SPDX-License-Identifier: MIT

package webrtc

import "fmt"

// PriorityType describes the relative priority of an RTP sender or data channel.
// https://www.w3.org/TR/webrtc-priority/#dom-rtcprioritytype
type PriorityType int

const (
	// PriorityTypeUnknown leaves the priority unspecified.
	PriorityTypeUnknown PriorityType = iota
	// PriorityTypeVeryLow indicates below-normal priority.
	PriorityTypeVeryLow
	// PriorityTypeLow is the default priority.
	PriorityTypeLow
	// PriorityTypeMedium indicates high priority.
	PriorityTypeMedium
	// PriorityTypeHigh indicates extra-high priority.
	PriorityTypeHigh
)

// String returns the WebRTC name of the priority.
func (p PriorityType) String() string {
	switch p {
	case PriorityTypeVeryLow:
		return "very-low"
	case PriorityTypeLow:
		return "low"
	case PriorityTypeMedium:
		return "medium"
	case PriorityTypeHigh:
		return "high"
	default:
		return ErrUnknownType.Error()
	}
}

// MarshalText returns the WebRTC name of the priority.
func (p PriorityType) MarshalText() ([]byte, error) {
	if p < PriorityTypeVeryLow || p > PriorityTypeHigh {
		return nil, ErrUnknownType
	}

	return []byte(p.String()), nil
}

// UnmarshalText parses a WebRTC priority.
func (p *PriorityType) UnmarshalText(raw []byte) error {
	for value := PriorityTypeVeryLow; value <= PriorityTypeHigh; value++ {
		if string(raw) == value.String() {
			*p = value

			return nil
		}
	}

	return fmt.Errorf("%w: %s", ErrUnknownType, raw)
}

func (p PriorityType) orDefault(fallback PriorityType) PriorityType {
	if p == PriorityTypeUnknown {
		return fallback
	}

	return p
}
