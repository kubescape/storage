package common

import (
	"testing"

	"github.com/kubescape/k8s-interface/instanceidhandler/v1/helpers"
	"github.com/stretchr/testify/assert"
)

func TestIsComplete(t *testing.T) {
	tests := []struct {
		name           string
		oldAnnotations map[string]string
		newAnnotations map[string]string
		want           bool
	}{
		{
			name:           "nil maps",
			oldAnnotations: nil,
			newAnnotations: nil,
			want:           false,
		},
		{
			name:           "empty maps",
			oldAnnotations: map[string]string{},
			newAnnotations: map[string]string{},
			want:           false,
		},
		{
			name: "old missing status key",
			oldAnnotations: map[string]string{
				helpers.CompletionMetadataKey: helpers.Full,
			},
			newAnnotations: map[string]string{
				helpers.CompletionMetadataKey: helpers.Partial,
			},
			want: false,
		},
		{
			name: "old missing completion key",
			oldAnnotations: map[string]string{
				helpers.StatusMetadataKey: helpers.Completed,
			},
			newAnnotations: map[string]string{
				helpers.CompletionMetadataKey: helpers.Partial,
			},
			want: false,
		},
		{
			name: "old learning partial with new partial",
			oldAnnotations: map[string]string{
				helpers.StatusMetadataKey:     helpers.Learning,
				helpers.CompletionMetadataKey: helpers.Partial,
			},
			newAnnotations: map[string]string{
				helpers.CompletionMetadataKey: helpers.Partial,
			},
			want: false,
		},
		{
			name: "old learning full with new full",
			oldAnnotations: map[string]string{
				helpers.StatusMetadataKey:     helpers.Learning,
				helpers.CompletionMetadataKey: helpers.Full,
			},
			newAnnotations: map[string]string{
				helpers.CompletionMetadataKey: helpers.Full,
			},
			want: false,
		},
		{
			name: "old completed full with nil new annotations",
			oldAnnotations: map[string]string{
				helpers.StatusMetadataKey:     helpers.Completed,
				helpers.CompletionMetadataKey: helpers.Full,
			},
			newAnnotations: nil,
			want:           true,
		},
		{
			name: "old completed full with new partial",
			oldAnnotations: map[string]string{
				helpers.StatusMetadataKey:     helpers.Completed,
				helpers.CompletionMetadataKey: helpers.Full,
			},
			newAnnotations: map[string]string{
				helpers.CompletionMetadataKey: helpers.Partial,
			},
			want: true,
		},
		{
			name: "old completed full with new full",
			oldAnnotations: map[string]string{
				helpers.StatusMetadataKey:     helpers.Completed,
				helpers.CompletionMetadataKey: helpers.Full,
			},
			newAnnotations: map[string]string{
				helpers.CompletionMetadataKey: helpers.Full,
			},
			want: true,
		},
		{
			name: "old completed partial with nil new annotations",
			oldAnnotations: map[string]string{
				helpers.StatusMetadataKey:     helpers.Completed,
				helpers.CompletionMetadataKey: helpers.Partial,
			},
			newAnnotations: nil,
			want:           false,
		},
		{
			name: "old completed partial with missing new completion",
			oldAnnotations: map[string]string{
				helpers.StatusMetadataKey:     helpers.Completed,
				helpers.CompletionMetadataKey: helpers.Partial,
			},
			newAnnotations: map[string]string{},
			want:           false,
		},
		{
			name: "old completed partial with new full allows upgrade",
			oldAnnotations: map[string]string{
				helpers.StatusMetadataKey:     helpers.Completed,
				helpers.CompletionMetadataKey: helpers.Partial,
			},
			newAnnotations: map[string]string{
				helpers.CompletionMetadataKey: helpers.Full,
			},
			want: false,
		},
		{
			name: "old completed partial with new partial blocks update",
			oldAnnotations: map[string]string{
				helpers.StatusMetadataKey:     helpers.Completed,
				helpers.CompletionMetadataKey: helpers.Partial,
			},
			newAnnotations: map[string]string{
				helpers.CompletionMetadataKey: helpers.Partial,
			},
			want: true,
		},
		{
			name: "old completed with unknown completion",
			oldAnnotations: map[string]string{
				helpers.StatusMetadataKey:     helpers.Completed,
				helpers.CompletionMetadataKey: "unknown",
			},
			newAnnotations: map[string]string{
				helpers.CompletionMetadataKey: helpers.Partial,
			},
			want: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, IsComplete(tt.oldAnnotations, tt.newAnnotations))
		})
	}
}
