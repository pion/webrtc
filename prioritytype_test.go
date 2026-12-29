// SPDX-FileCopyrightText: 2026 The Pion community <https://pion.ly>
// SPDX-License-Identifier: MIT

package webrtc

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestPriorityType(t *testing.T) {
	for raw, priority := range map[string]PriorityType{
		"very-low": PriorityTypeVeryLow,
		"low":      PriorityTypeLow,
		"medium":   PriorityTypeMedium,
		"high":     PriorityTypeHigh,
	} {
		encoded, err := json.Marshal(priority)
		require.NoError(t, err)
		require.Equal(t, `"`+raw+`"`, string(encoded))

		var decoded PriorityType
		require.NoError(t, json.Unmarshal(encoded, &decoded))
		require.Equal(t, priority, decoded)
	}

	var encoding RTPEncodingParameters
	require.ErrorIs(t, json.Unmarshal([]byte(`{"priority":"invalid"}`), &encoding), ErrUnknownType)
}
