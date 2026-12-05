package utils

import (
	"net/http"
	"strings"

	"k8s.io/apiserver/pkg/endpoints/request"
)

// ExtractKindAndVerb returns the resource and verb of r, from its RequestInfo
// when the context has one and from the URL path otherwise.
func ExtractKindAndVerb(r *http.Request) (kind, verb string) {
	reqInfo, ok := request.RequestInfoFrom(r.Context())
	if ok {
		if !reqInfo.IsResourceRequest || reqInfo.Resource == "" {
			return "unknown", reqInfo.Verb
		}
		return reqInfo.Resource, reqInfo.Verb
	}
	// fallback:
	return extractKindAndVerbFromPath(r)
}

func extractKindAndVerbFromPath(r *http.Request) (kind, verb string) {
	// Example: /apis/spdx.softwarecomposition.kubescape.io/v1beta1/namespaces/foo/configurationscansummaries
	//          /apis/spdx.softwarecomposition.kubescape.io/v1beta1/namespaces/default/applicationprofiles
	path := r.URL.Path
	if strings.HasPrefix(path, "/apis/spdx.softwarecomposition.kubescape.io/v1beta1/") {
		parts := strings.Split(path[1:], "/")
		// Look for "namespaces" in the path
		for i, part := range parts {
			if part == "namespaces" && i+2 < len(parts) {
				// The kind is after the namespace name
				return parts[i+2], r.Method
			}
		}
		// If "namespaces" is not present, fallback to the current logic
		if len(parts) >= 4 && parts[3] != "" {
			return parts[3], r.Method
		}
	}
	return "unknown", r.Method
}
