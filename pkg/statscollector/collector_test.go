package statscollector

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
)

// A request that resolves to no kind must not open a stats bucket under the
// empty string: GetStats keys its result map on the kind, so an empty key is
// indistinguishable from a missing one for anything reading the snapshot.
func TestHandlerDoesNotRecordAnEmptyKind(t *testing.T) {
	sc := NewStatsCollector()
	h := sc.Handler(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))

	req := httptest.NewRequest("DELETE", "/apis/spdx.softwarecomposition.kubescape.io/v1beta1/", nil)
	h.ServeHTTP(httptest.NewRecorder(), req)

	snapshot := sc.GetStats(false)
	assert.NotContains(t, snapshot, "", "stats snapshot must not contain an empty kind")
	assert.Contains(t, snapshot, "unknown", "an unresolvable path belongs under the unknown kind")
}
