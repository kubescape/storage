package v1beta1

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestIgnoreRuleProvenanceFields(t *testing.T) {
	rule := IgnoreRule{
		Vulnerability:    "CVE-2021-44228",
		FixState:         "not-fixed",
		SourceKind:       "SecurityException",
		SourceName:       "allow-log4j",
		SourceNamespace:  "production",
		Justification:    "vulnerable_code_not_present",
		ImpactStatement:  "Vulnerable component is not loaded into the memory",
		SourceUID:        "6f1c2b9e-4a7d-4f6e-9c1a-2d3e4f5a6b7c",
		SourceGeneration: 3,
	}

	t.Run("JSON round-trip preserves provenance fields", func(t *testing.T) {
		raw, err := json.Marshal(rule)
		require.NoError(t, err)
		assert.Contains(t, string(raw), `"sourceKind":"SecurityException"`)
		assert.Contains(t, string(raw), `"sourceUID":"6f1c2b9e-4a7d-4f6e-9c1a-2d3e4f5a6b7c"`)
		assert.Contains(t, string(raw), `"sourceGeneration":3`)

		var got IgnoreRule
		require.NoError(t, json.Unmarshal(raw, &got))
		assert.Equal(t, rule, got)
	})

	t.Run("DeepCopy preserves provenance fields", func(t *testing.T) {
		clone := rule.DeepCopy()
		assert.Equal(t, rule, *clone)

		clone.SourceName = "mutated"
		assert.Equal(t, "allow-log4j", rule.SourceName, "mutating the clone must not affect the original")
	})
}

func TestIgnoreRuleProtobufRoundTrip(t *testing.T) {
	rule := IgnoreRule{
		Vulnerability:    "CVE-2021-44228",
		FixState:         "not-fixed",
		Package:          &IgnoreRulePackage{Name: "log4j", Version: "2.14.0"},
		SourceKind:       "SecurityException",
		SourceName:       "allow-log4j",
		SourceNamespace:  "production",
		Justification:    "vulnerable_code_not_present",
		ImpactStatement:  "Vulnerable component is not loaded into the memory",
		SourceUID:        "6f1c2b9e-4a7d-4f6e-9c1a-2d3e4f5a6b7c",
		SourceGeneration: 3,
	}

	data, err := rule.Marshal()
	require.NoError(t, err)

	var got IgnoreRule
	require.NoError(t, got.Unmarshal(data))

	assert.Equal(t, rule, got)
}

// A suppression stored before SourceUID and SourceGeneration were recorded
// has neither, and its JSON does not gain them.
func TestIgnoreRuleWithoutSourceVersion(t *testing.T) {
	raw, err := json.Marshal(IgnoreRule{Vulnerability: "CVE-2021-44228", SourceKind: "SecurityException"})
	require.NoError(t, err)
	assert.NotContains(t, string(raw), "sourceUID")
	assert.NotContains(t, string(raw), "sourceGeneration")

	var got IgnoreRule
	require.NoError(t, json.Unmarshal([]byte(`{"vulnerability":"CVE-2021-44228","sourceKind":"SecurityException"}`), &got))
	assert.Empty(t, got.SourceUID)
	assert.Zero(t, got.SourceGeneration)
}
