package file

import (
	"fmt"
	"testing"

	"github.com/kubescape/storage/pkg/apis/softwarecomposition"
	"github.com/kubescape/storage/pkg/registry/file/dynamicpathdetector"
	"github.com/stretchr/testify/require"
)

// Every save analyzes the endpoints again, so an endpoint must come out of a
// second save as it came out of the first.
func TestEndpointSurvivesResave(t *testing.T) {
	for _, tt := range []struct{ endpoint, want string }{
		{endpoint: ":80/100%25/off", want: ":80/100%25/off"},
		{endpoint: ":80/a%3Fb", want: ":80/a%3Fb"},
		{endpoint: ":80/a%23b", want: ":80/a%23b"},
		{endpoint: ":80/a%20b", want: ":80/a%20b"},
		{endpoint: ":80/a%2Fb", want: ":80/a%2Fb"},
		{endpoint: ":80/%2A/b", want: ":80/%2A/b"},
		{endpoint: ":80/caf%C3%A9", want: ":80/caf%C3%A9"},
		{endpoint: ":80/a?b=c", want: ":80/a"},
		{endpoint: ":80/users/⋯", want: ":80/users/⋯"},
		{endpoint: ":80/users/⋯/a%20b", want: ":80/users/⋯/a%20b"},
		{endpoint: ":80/a/*/b", want: ":80/a/*/b"},
		{endpoint: ":80/", want: ":80/"},
	} {
		t.Run(tt.endpoint, func(t *testing.T) {
			spec := softwarecomposition.ContainerProfileSpec{
				Endpoints: []softwarecomposition.HTTPEndpoint{{Endpoint: tt.endpoint, Methods: []string{"GET"}}},
			}
			for save := 1; save <= 3; save++ {
				spec = DeflateContainerProfileSpec(spec, nil, dynamicpathdetector.DefaultCollapseSettings())
				require.Len(t, spec.Endpoints, 1, "save %d", save)
				require.Equal(t, tt.want, spec.Endpoints[0].Endpoint, "save %d", save)
			}
		})
	}
}

// An endpoint collapsed by one save must stay collapsed, and absorb a new
// path, in the next.
func TestCollapsedEndpointSurvivesResave(t *testing.T) {
	settings := dynamicpathdetector.DefaultCollapseSettings()
	var spec softwarecomposition.ContainerProfileSpec
	for i := 0; i <= settings.EndpointDynamicThreshold; i++ {
		spec.Endpoints = append(spec.Endpoints, softwarecomposition.HTTPEndpoint{
			Endpoint: fmt.Sprintf(":80/users/u%%20%d", i), Methods: []string{"GET"},
		})
	}
	want := ":80/users/" + dynamicpathdetector.DynamicIdentifier
	for save := 1; save <= 3; save++ {
		spec = DeflateContainerProfileSpec(spec, nil, settings)
		require.Len(t, spec.Endpoints, 1, "save %d", save)
		require.Equal(t, want, spec.Endpoints[0].Endpoint, "save %d", save)
		spec.Endpoints = append(spec.Endpoints, softwarecomposition.HTTPEndpoint{
			Endpoint: fmt.Sprintf(":80/users/new%%25%d", save), Methods: []string{"GET"},
		})
	}
}
