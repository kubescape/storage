package dynamicpathdetector

import (
	"encoding/json"
	"fmt"
	"net/netip"
	"net/url"
	"slices"
	"strings"

	"github.com/kubescape/go-logger"
	loggerhelpers "github.com/kubescape/go-logger/helpers"
	types "github.com/kubescape/storage/pkg/apis/softwarecomposition"
	"github.com/kubescape/storage/pkg/apis/softwarecomposition/consts"
)

func isWildcardPort(port string) bool {
	return port == "0"
}

func AnalyzeEndpoints(endpoints *[]types.HTTPEndpoint, analyzer *PathAnalyzer) []types.HTTPEndpoint {
	if len(*endpoints) == 0 {
		return nil
	}

	// First pass: build the analyzer trie from each endpoint's true (port,
	// path) tuple. Each port keys a separate sub-tree, so :0/foo and
	// :443/foo are analyzed independently — :443/foo is NOT rewritten to
	// :0/foo just because some unrelated endpoint also uses :0.
	for _, endpoint := range *endpoints {
		_, _ = AnalyzeURL(endpoint.Endpoint, analyzer)
	}

	// Second pass: process endpoints with their original ports.
	var newEndpoints []*types.HTTPEndpoint
	for _, endpoint := range *endpoints {
		ep := endpoint
		processedEndpoint, err := ProcessEndpoint(&ep, analyzer, newEndpoints)
		if processedEndpoint == nil && err == nil || err != nil {
			continue
		}
		newEndpoints = append(newEndpoints, processedEndpoint)
	}

	// Cross-port folding happens here: only same-(path, direction) siblings
	// of an explicit :0 wildcard get absorbed into it.
	newEndpoints = MergeDuplicateEndpoints(newEndpoints)

	return convertPointerToValueSlice(newEndpoints)
}

func ProcessEndpoint(endpoint *types.HTTPEndpoint, analyzer *PathAnalyzer, newEndpoints []*types.HTTPEndpoint) (*types.HTTPEndpoint, error) {
	analyzeURL, err := AnalyzeURL(endpoint.Endpoint, analyzer)
	if err != nil {
		return nil, err
	}

	if analyzeURL != endpoint.Endpoint {
		endpoint.Endpoint = analyzeURL

		for i, e := range newEndpoints {
			if getEndpointKey(e) == getEndpointKey(endpoint) {
				newEndpoints[i].Methods = MergeStrings(e.Methods, endpoint.Methods)
				mergeHeaders(e, endpoint)
				return nil, nil
			}
		}

		dynamicEndpoint := types.HTTPEndpoint{
			Endpoint:  analyzeURL,
			Methods:   endpoint.Methods,
			Internal:  endpoint.Internal,
			Direction: endpoint.Direction,
			Headers:   endpoint.Headers,
		}

		return &dynamicEndpoint, nil
	}

	return endpoint, nil
}

func AnalyzeURL(urlString string, analyzer *PathAnalyzer) (string, error) {
	if !strings.HasPrefix(urlString, "http://") && !strings.HasPrefix(urlString, "https://") {
		urlString = "http://" + addBracketsIfIPv6(urlString)
	}

	if err := isValidURL(urlString); err != nil {
		return "", err
	}

	parsedURL, err := url.Parse(urlString)
	if err != nil {
		return "", err
	}

	port := parsedURL.Port()

	path, _ := analyzer.AnalyzePath(writtenPath(parsedURL), port)
	if path == "/." {
		path = "/"
	}
	return ":" + port + path, nil
}

// writtenPath returns the path of u as it was written, still escaped. The
// result is stored and parsed again on the next save, where a decoded %, ? or
// # would make the URL invalid or end the path early.
//
// EscapedPath alone is not enough: it also escapes DynamicIdentifier, which
// would turn a collapsed segment into a literal one. url.Parse keeps the
// written path in RawPath when it is not the default encoding of Path.
func writtenPath(u *url.URL) string {
	if u.RawPath != "" {
		return u.RawPath
	}
	return u.EscapedPath()
}

// addBracketsIfIPv6 looks at the authority part (before the first "/") of a
// scheme-less input and brackets it if it is a bare IPv6 address, so that
// url.Parse reads it as a host instead of splitting on every colon in the
// address. Non-IPv6 input, and input that is already bracketed, is returned
// unchanged.
func addBracketsIfIPv6(urlString string) string {
	authority := urlString
	rest := ""
	if idx := strings.IndexByte(urlString, '/'); idx >= 0 {
		authority = urlString[:idx]
		rest = urlString[idx:]
	}

	if strings.HasPrefix(authority, "[") {
		return urlString
	}

	if addr, err := netip.ParseAddr(authority); err == nil && addr.Is6() {
		return "[" + authority + "]" + rest
	}

	if idx := strings.LastIndex(authority, ":"); idx >= 0 {
		host := authority[:idx]
		port := authority[idx+1:]
		if addr, err := netip.ParseAddr(host); err == nil && addr.Is6() && isAllDigits(port) {
			return "[" + host + "]:" + port + rest
		}
	}

	return urlString
}

func isAllDigits(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

// splitEndpointPortAndPath splits the canonical `:<port><path>` form
// produced by AnalyzeURL into its (port, path) parts.
//
// Defensive contract: AnalyzeURL guarantees a leading `:` and a port
// segment, but callers and tests sometimes pass bare paths (e.g.
// "/health") for ad-hoc lookups. To keep merge keys deterministic,
// this helper returns empty port + leading-slash-normalised path for
// any input that does not start with `:`. The empty string returns
// ("", "/") to match the original fall-through behavior.
func splitEndpointPortAndPath(endpoint string) (string, string) {
	if !strings.HasPrefix(endpoint, ":") {
		if endpoint == "" {
			return "", "/"
		}
		if !strings.HasPrefix(endpoint, "/") {
			endpoint = "/" + endpoint
		}
		return "", endpoint
	}
	s := endpoint[1:]
	idx := strings.Index(s, "/")
	if idx == -1 {
		return s, "/"
	}
	return s[:idx], s[idx:]
}

// MergeDuplicateEndpoints folds duplicates and merges same-path specific-port
// endpoints into a wildcard-port (:0) sibling. Folding is symmetric and is
// keyed on the same triple HTTPEndpoint.Equal compares — (Endpoint,
// Direction, Internal). An Internal=false endpoint will therefore NOT merge
// with an Internal=true sibling even if their path and direction match.
//
//   - If a specific-port endpoint is encountered AFTER its :0 sibling, the
//     specific-port methods/headers are merged INTO the wildcard entry.
//   - If a specific-port endpoint is encountered BEFORE its :0 sibling, it
//     is initially recorded; when the wildcard arrives we sweep `seen` for
//     same-(path, direction, Internal) specific-port siblings, fold them
//     into the wildcard, and remove them from the output.
//
// This contract was tightened on the back of upstream review on
// kubescape/storage#316 — a single :0 entry must NOT cause unrelated
// concrete-port endpoints to be wildcarded; only same-path same-Internal
// siblings fold.
func MergeDuplicateEndpoints(endpoints []*types.HTTPEndpoint) []*types.HTTPEndpoint {
	seen := make(map[string]*types.HTTPEndpoint)
	var newEndpoints []*types.HTTPEndpoint
	for _, endpoint := range endpoints {
		key := getEndpointKey(endpoint)

		if existing, found := seen[key]; found {
			existing.Methods = MergeStrings(existing.Methods, endpoint.Methods)
			mergeHeaders(existing, endpoint)
			continue
		}

		port, pathPart := splitEndpointPortAndPath(endpoint.Endpoint)

		if isWildcardPort(port) {
			// Wildcard arriving after specific-port siblings — sweep `seen`
			// for any same-(path, direction, Internal) specific-port entries
			// already recorded, fold them into the wildcard, then drop them
			// from the output slice.
			for k, e := range seen {
				ePort, ePath := splitEndpointPortAndPath(e.Endpoint)
				if isWildcardPort(ePort) || ePath != pathPart ||
					e.Direction != endpoint.Direction || e.Internal != endpoint.Internal {
					continue
				}
				endpoint.Methods = MergeStrings(endpoint.Methods, e.Methods)
				mergeHeaders(endpoint, e)
				delete(seen, k)
				newEndpoints = removeEndpoint(newEndpoints, e)
			}
			seen[key] = endpoint
			newEndpoints = append(newEndpoints, endpoint)
			continue
		}

		// Specific port: if a wildcard sibling for the same
		// (path, direction, Internal) is already in `seen`, fold this entry
		// into it. The wildcardKey shape MUST match getEndpointKey exactly so
		// the lookup hits the same map slot the wildcard was inserted under.
		// Both formats derive from buildEndpointKey to remove the
		// duplication risk.
		wildcardKey := buildEndpointKey(":0"+pathPart, endpoint.Direction, endpoint.Internal)
		if existing, found := seen[wildcardKey]; found {
			existing.Methods = MergeStrings(existing.Methods, endpoint.Methods)
			mergeHeaders(existing, endpoint)
			continue
		}

		seen[key] = endpoint
		newEndpoints = append(newEndpoints, endpoint)
	}

	return newEndpoints
}

// removeEndpoint returns a new slice with the first occurrence of target
// removed (compared by pointer). Used by MergeDuplicateEndpoints when a
// previously-recorded specific-port entry is absorbed into a later wildcard.
//
// NOTE — in-place backing-array mutation: the `append(s[:i], s[i+1:]...)`
// pattern shifts elements left within the original backing array, leaving
// a stale pointer at s[len-1] outside the returned slice. The sole caller
// immediately replaces `newEndpoints` with the return value, so there is
// no live alias today. If a future refactor stores intermediate slice
// references, swap to a copy-based removal to avoid action-at-a-distance.
func removeEndpoint(s []*types.HTTPEndpoint, target *types.HTTPEndpoint) []*types.HTTPEndpoint {
	for i, e := range s {
		if e == target {
			return append(s[:i], s[i+1:]...)
		}
	}
	return s
}

// getEndpointKey returns a key that uniquely identifies an HTTPEndpoint by
// the same fields HTTPEndpoint.Equal compares: Endpoint, Direction, Internal.
// Both this function and the wildcard-key construction in
// MergeDuplicateEndpoints route through buildEndpointKey so the format can't
// drift between the two callsites.
func getEndpointKey(endpoint *types.HTTPEndpoint) string {
	return buildEndpointKey(endpoint.Endpoint, endpoint.Direction, endpoint.Internal)
}

// buildEndpointKey is the single source of truth for the endpoint-lookup
// key shape used by MergeDuplicateEndpoints. Inlining the fmt.Sprintf at
// two callsites is what allowed the two formats to drift in the past
// (e.g. one with %s|%s|%t and another with %s|%s|%v). Keep this helper
// the only producer of the key.
func buildEndpointKey(endpoint string, direction consts.NetworkDirection, internal bool) string {
	return fmt.Sprintf("%s|%s|%t", endpoint, direction, internal)
}

func mergeHeaders(existing, new *types.HTTPEndpoint) {
	existingHeaders, err := endpointHeaders(existing)
	if err != nil {
		return
	}

	newHeaders, err := endpointHeaders(new)
	if err != nil || len(newHeaders) == 0 {
		return
	}

	for k, v := range newHeaders {
		if _, exists := existingHeaders[k]; exists {
			existingHeaders[k] = mergeHeaderValues(existingHeaders[k], v)
		} else {
			existingHeaders[k] = v
		}
	}

	rawJSON, err := json.Marshal(existingHeaders)
	if err != nil {
		// Don't pollute stdout from a library function. The caller has
		// no signal-back path here (mergeHeaders is a void helper) so
		// log at Debug and bail — leaving Headers untouched is the
		// safer choice than corrupting them with a partial marshal.
		logger.L().Debug("mergeHeaders: failed to marshal merged headers, leaving existing untouched",
			loggerhelpers.Error(err))
		return
	}

	existing.Headers = rawJSON
}

// mergeHeaderValues returns the distinct values of both lists, sorted. The
// merged headers are written into the stored profile, so their order must not
// depend on map iteration: a set's slice would make the same merge serialize
// differently every time, and an unchanged profile look changed on each save.
func mergeHeaderValues(existing, added []string) []string {
	merged := append(slices.Clone(existing), added...)
	slices.Sort(merged)
	return slices.Compact(merged)
}

// endpointHeaders returns the headers of an endpoint as a map that can be
// added to. An endpoint without headers, or with JSON null as its headers,
// has none: GetHeaders fails on the first and returns a nil map for the
// second, which made the merge drop the other endpoint's headers or panic.
func endpointHeaders(e *types.HTTPEndpoint) (map[string][]string, error) {
	if len(e.Headers) == 0 {
		return map[string][]string{}, nil
	}
	headers, err := e.GetHeaders()
	if err != nil {
		return nil, err
	}
	if headers == nil {
		headers = map[string][]string{}
	}
	return headers, nil
}

func convertPointerToValueSlice(m []*types.HTTPEndpoint) []types.HTTPEndpoint {
	result := make([]types.HTTPEndpoint, 0, len(m))
	for _, v := range m {
		if v != nil {
			result = append(result, *v)
		}
	}
	return result
}

func isValidURL(rawURL string) error {
	_, err := url.ParseRequestURI(rawURL)
	return err
}
