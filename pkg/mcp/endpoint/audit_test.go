package endpoint

import (
	"testing"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/assert"
)

func TestResultTruncated(t *testing.T) {
	text := func(s string) *mcp.CallToolResult { return mcp.NewToolResultText(s) }
	for _, tc := range []struct {
		name string
		res  *mcp.CallToolResult
		want bool
	}{
		{"nil", nil, false},
		{"truncated", text(`{"total":3,"returned":1,"truncated":true,"next_offset":1}`), true},
		{"whole", text(`{"total":1,"returned":1,"truncated":false}`), false},
		{"continue token", text(`{"vulnerability_manifests":{"manifests":[]},"continue":"404"}`), true},
		{"empty continue", text(`{"vulnerability_manifests":{"manifests":[]},"continue":""}`), false},
		{"null continue", text(`{"summaries":[],"continue":null}`), false},
		{"no paging fields", text(`{"name":"nginx"}`), false},
		{"not an object", text(`[1,2,3]`), false},
		{"not JSON", text(`plain text`), false},
		{"error", mcp.NewToolResultError(`{"code":"TIMEOUT","truncated":true}`), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, resultTruncated(tc.res))
		})
	}
}
