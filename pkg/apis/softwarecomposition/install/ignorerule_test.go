package install

import (
	"testing"

	"github.com/kubescape/storage/pkg/apis/softwarecomposition"
	"github.com/kubescape/storage/pkg/apis/softwarecomposition/v1beta1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/runtime"
)

// A suppression's SourceUID and SourceGeneration survive the conversion to
// the internal version and back, which every stored report goes through, for
// the ignored matches of a report as kubevuln writes them.
func TestIgnoreRuleSourceVersionSurvivesConversion(t *testing.T) {
	scheme := runtime.NewScheme()
	Install(scheme)

	rule := v1beta1.IgnoreRule{
		Vulnerability:    "CVE-2021-44228",
		FixState:         "not_affected",
		SourceKind:       "SecurityException",
		SourceName:       "SecurityException/production/allow-log4j",
		SourceNamespace:  "production",
		SourceUID:        "6f1c2b9e-4a7d-4f6e-9c1a-2d3e4f5a6b7c",
		SourceGeneration: 3,
	}
	in := &v1beta1.VulnerabilityManifest{}
	in.Spec.Payload.IgnoredMatches = []v1beta1.IgnoredMatch{{
		Match:              v1beta1.Match{Vulnerability: v1beta1.Vulnerability{VulnerabilityMetadata: v1beta1.VulnerabilityMetadata{ID: "CVE-2021-44228"}}},
		AppliedIgnoreRules: []v1beta1.IgnoreRule{rule, {Vulnerability: "CVE-2021-44228"}},
	}}

	internal := &softwarecomposition.VulnerabilityManifest{}
	require.NoError(t, scheme.Convert(in, internal, nil))
	got := internal.Spec.Payload.IgnoredMatches[0].AppliedIgnoreRules[0]
	assert.Equal(t, "6f1c2b9e-4a7d-4f6e-9c1a-2d3e4f5a6b7c", got.SourceUID)
	assert.Equal(t, int64(3), got.SourceGeneration)

	out := &v1beta1.VulnerabilityManifest{}
	require.NoError(t, scheme.Convert(internal, out, nil))
	assert.Equal(t, in.Spec.Payload.IgnoredMatches, out.Spec.Payload.IgnoredMatches)

	// The rule's own conversion functions, which copy field by field.
	var one softwarecomposition.IgnoreRule
	require.NoError(t, v1beta1.Convert_v1beta1_IgnoreRule_To_softwarecomposition_IgnoreRule(&rule, &one, nil))
	var back v1beta1.IgnoreRule
	require.NoError(t, v1beta1.Convert_softwarecomposition_IgnoreRule_To_v1beta1_IgnoreRule(&one, &back, nil))
	assert.Equal(t, rule, back)
}
