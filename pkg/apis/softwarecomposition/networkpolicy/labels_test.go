package networkpolicy

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestIsIgnoredLabel(t *testing.T) {
	tests := []struct {
		label string
		want  bool
	}{
		// Explicitly kept Kubernetes recommended labels
		{label: "app.kubernetes.io/name", want: false},
		{label: "app.kubernetes.io/part-of", want: false},
		{label: "app.kubernetes.io/component", want: false},

		// Ignored labels
		{label: "app.kubernetes.io/instance", want: true},
		{label: "app.kubernetes.io/version", want: true},
		{label: "app.kubernetes.io/managed-by", want: true},
		{label: "app.kubernetes.io/created-by", want: true},
		{label: "app.kubernetes.io/owner", want: true},
		{label: "app.kubernetes.io/revision", want: true},
		{label: "statefulset.kubernetes.io/pod-name", want: true},
		{label: "apps.kubernetes.io/pod-index", want: true},
		{label: "scheduler.alpha.kubernetes.io/node-selector", want: true},
		{label: "pod-template-hash", want: true},
		{label: "controller-revision-hash", want: true},
		{label: "pod-template-generation", want: true},
		{label: "helm.sh/chart", want: true},

		// Unknown / custom labels are not ignored
		{label: "", want: false},
		{label: "app", want: false},
		{label: "custom.example.com/tier", want: false},
	}

	for _, tt := range tests {
		t.Run(tt.label, func(t *testing.T) {
			assert.Equal(t, tt.want, IsIgnoredLabel(tt.label))
		})
	}
}
