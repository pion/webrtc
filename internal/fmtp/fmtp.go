// SPDX-FileCopyrightText: 2026 The Pion community <https://pion.ly>
// SPDX-License-Identifier: MIT

// Package fmtp implements per codec parsing of fmtp lines
package fmtp

import (
	"strings"
)

// ClockRateOrDefault replaces an omitted (zero) clock rate with the codec's default.
func ClockRateOrDefault(mimeType string, clockRate uint32) uint32 {
	if clockRate != 0 {
		return clockRate
	}
	switch {
	case strings.EqualFold(mimeType, "audio/opus"), strings.EqualFold(mimeType, "audio/red"):
		return 48000
	case strings.EqualFold(mimeType, "audio/pcmu"), strings.EqualFold(mimeType, "audio/pcma"):
		return 8000
	}

	return 90000
}

// DefaultChannels returns the channel count implied by an omitted encoding
// parameter: RFC 8866 says one for audio, except Opus which RFC 7587 fixes
// at two. Opus RED uses the same channel count as Opus. Video has no channel
// count, so it returns zero.
func DefaultChannels(mimeType string) uint16 {
	switch {
	case strings.EqualFold(mimeType, "audio/opus"), strings.EqualFold(mimeType, "audio/red"):
		return 2
	case len(mimeType) >= 6 && strings.EqualFold(mimeType[:6], "audio/"):
		return 1
	}

	return 0
}

func parseParameters(line string) map[string]string {
	parameters := make(map[string]string)

	for p := range strings.SplitSeq(line, ";") {
		pp := strings.SplitN(strings.TrimSpace(p), "=", 2)
		key := strings.ToLower(pp[0])
		var value string
		if len(pp) > 1 {
			value = pp[1]
		}
		parameters[key] = value
	}

	return parameters
}

// ClockRateEqual checks whether two clock rates are equal.
func ClockRateEqual(mimeType string, valA, valB uint32) bool {
	// Lots of users use formats without setting clock rate or channels.
	// In this case, use default values.
	// It would be better to remove this exception in a future major release.

	return ClockRateOrDefault(mimeType, valA) == ClockRateOrDefault(mimeType, valB)
}

// ChannelsEqual checks whether two channels are equal.
func ChannelsEqual(mimeType string, valA, valB uint16) bool {
	// Lots of users use formats without setting clock rate or channels.
	// In this case, use default values.
	// It would be better to remove this exception in a future major release.
	if valA == 0 {
		valA = DefaultChannels(mimeType)
	}
	if valB == 0 {
		valB = DefaultChannels(mimeType)
	}

	// RFC8866: channel count "is OPTIONAL and may be omitted
	// if the number of channels is one".
	if valA == 0 {
		valA = 1
	}
	if valB == 0 {
		valB = 1
	}

	return valA == valB
}

func paramsEqual(valA, valB map[string]string) bool {
	for k, v := range valA {
		if vb, ok := valB[k]; ok && !strings.EqualFold(vb, v) {
			return false
		}
	}

	for k, v := range valB {
		if va, ok := valA[k]; ok && !strings.EqualFold(va, v) {
			return false
		}
	}

	return true
}

// FMTP interface for implementing custom
// FMTP parsers based on MimeType.
type FMTP interface {
	// MimeType returns the MimeType associated with
	// the fmtp
	MimeType() string
	// Match compares two fmtp descriptions for
	// compatibility based on the MimeType
	Match(f FMTP) bool
	// Parameter returns a value for the associated key
	// if contained in the parsed fmtp string
	Parameter(key string) (string, bool)
}

// Parse parses an fmtp string based on the MimeType.
func Parse(mimeType string, clockRate uint32, channels uint16, line string) FMTP {
	var fmtp FMTP

	parameters := parseParameters(line)

	switch {
	case strings.EqualFold(mimeType, "video/h264"):
		fmtp = &h264FMTP{
			clockRate:  clockRate,
			parameters: parameters,
		}

	case strings.EqualFold(mimeType, "video/h265"):
		fmtp = &h265FMTP{
			clockRate:  clockRate,
			parameters: parameters,
		}

	case strings.EqualFold(mimeType, "video/vp9"):
		fmtp = &vp9FMTP{
			clockRate:  clockRate,
			parameters: parameters,
		}

	case strings.EqualFold(mimeType, "video/av1"):
		fmtp = &av1FMTP{
			clockRate:  clockRate,
			parameters: parameters,
		}

	default:
		fmtp = &genericFMTP{
			mimeType:   mimeType,
			clockRate:  clockRate,
			channels:   channels,
			parameters: parameters,
		}
	}

	return fmtp
}

type genericFMTP struct {
	mimeType   string
	clockRate  uint32
	channels   uint16
	parameters map[string]string
}

func (g *genericFMTP) MimeType() string {
	return g.mimeType
}

// Match returns true if g and b are compatible fmtp descriptions
// The generic implementation is used for MimeTypes that are not defined.
func (g *genericFMTP) Match(b FMTP) bool {
	fmtp, ok := b.(*genericFMTP)
	if !ok {
		return false
	}

	return strings.EqualFold(g.mimeType, fmtp.MimeType()) &&
		ClockRateEqual(g.mimeType, g.clockRate, fmtp.clockRate) &&
		ChannelsEqual(g.mimeType, g.channels, fmtp.channels) &&
		paramsEqual(g.parameters, fmtp.parameters)
}

func (g *genericFMTP) Parameter(key string) (string, bool) {
	v, ok := g.parameters[key]

	return v, ok
}
