package tools

import (
	"context"
	"encoding/json"
	"math"
	"slices"
	"testing"

	"github.com/mark3labs/mcp-go/server"
	"github.com/stretchr/testify/require"
)

// FuzzPaging checks parsePage and paginate for any limit, offset and number
// of items: a page is accepted only when its limit is 1 to the maximum and its
// offset is not negative; a page holds the items from offset on, at most
// limit of them; next_offset is set exactly when items are left; and
// following next_offset from 0 returns every item once, in order.
func FuzzPaging(f *testing.F) {
	f.Add(uint16(7), 3.0, 0.0, true, false)
	f.Add(uint16(0), 1.0, 0.0, true, true)
	f.Add(uint16(500), 500.0, 499.0, true, true)
	f.Add(uint16(10), 0.0, 0.0, true, false)
	f.Add(uint16(10), 501.0, 0.0, true, false)
	f.Add(uint16(10), 1.5, -1.0, true, true)
	f.Add(uint16(10), 2.0, -1.0, false, true)
	f.Add(uint16(10), 2.0, 100.0, true, true)
	f.Add(uint16(10), 2.0, float64(1<<53), false, true)
	f.Add(uint16(10), 2.0, math.MaxFloat64, false, true)
	f.Add(uint16(10), math.NaN(), math.Inf(1), true, true)
	const defaultLimit, maxLimit = 100, 500
	f.Fuzz(func(t *testing.T, total uint16, limit, offset float64, setLimit, setOffset bool) {
		total %= 2000
		args := map[string]any{}
		if setLimit {
			args["limit"] = limit
		}
		if setOffset {
			args["offset"] = offset
		}
		// Above 2^53 a JSON number is not an exact integer, and how Go turns
		// such a float into an int depends on the platform: leave them out.
		if (setLimit && math.Abs(limit) > 1<<53) || (setOffset && math.Abs(offset) > 1<<53) {
			return
		}
		p, toolErr := parsePage(args, defaultLimit, maxLimit)
		valid := (!setLimit || (limit == math.Trunc(limit) && limit >= 1 && limit <= maxLimit)) &&
			(!setOffset || (offset == math.Trunc(offset) && offset >= 0))
		if toolErr != nil {
			require.True(t, toolErr.IsError)
			require.False(t, valid, "a valid page was refused: %v", args)
			return
		}
		require.True(t, valid, "an invalid page was accepted: %v -> %+v", args, p)
		wantLimit, wantOffset := defaultLimit, 0
		if setLimit {
			wantLimit = int(limit)
		}
		if setOffset {
			wantOffset = int(offset)
		}
		require.Equal(t, wantLimit, p.limit)
		require.Equal(t, wantOffset, p.offset)

		items := make([]int, total)
		for i := range items {
			items[i] = i
		}
		got, info := paginate(items, p)
		require.NotNil(t, got)
		require.Equal(t, len(items), info.Total)
		require.Equal(t, len(got), info.Returned)
		require.LessOrEqual(t, len(got), p.limit)
		if p.offset < len(items) {
			require.Equal(t, items[p.offset:p.offset+len(got)], got)
		} else {
			require.Empty(t, got)
		}
		left := p.offset < len(items) && p.offset+len(got) < len(items)
		require.Equal(t, left, info.Truncated)
		require.Equal(t, left, info.NextOffset != nil)
		if left {
			require.Equal(t, p.offset+len(got), *info.NextOffset)
		}

		// Following next_offset from the start returns every item once.
		walked := []int{}
		next := page{limit: p.limit}
		for pages := 0; ; pages++ {
			require.LessOrEqual(t, pages, len(items)+1, "the pages do not end")
			got, info := paginate(items, next)
			walked = append(walked, got...)
			if info.NextOffset == nil {
				break
			}
			next.offset = *info.NextOffset
		}
		require.Equal(t, items, walked)
	})
}

// fuzzValue makes a JSON value of any kind from the fuzzer's inputs.
func fuzzValue(kind uint8, num float64, str string) any {
	switch kind % 7 {
	case 0:
		return num
	case 1:
		return math.Trunc(num)
	case 2:
		return str
	case 3:
		return num > 0
	case 4:
		return nil
	case 5:
		return []any{str, num}
	default:
		return map[string]any{str: num}
	}
}

// toolArgNames returns the argument names of each tool s serves, from its
// input schema, sorted.
func toolArgNames(t testing.TB, s *server.MCPServer) map[string][]string {
	var list struct {
		Tools []struct {
			Name        string `json:"name"`
			InputSchema struct {
				Properties map[string]any `json:"properties"`
			} `json:"inputSchema"`
		} `json:"tools"`
	}
	require.NoError(t, json.Unmarshal(handle(t, s, "tools/list", map[string]any{}), &list))
	names := map[string][]string{}
	for _, tl := range list.Tools {
		for name := range tl.InputSchema.Properties {
			names[tl.Name] = append(names[tl.Name], name)
		}
		slices.Sort(names[tl.Name])
	}
	return names
}

// FuzzToolArguments starts from each golden call, which reads objects the
// golden test data holds, and sets one of the tool's arguments, or two
// different ones, to any JSON value, null included. Whatever the arguments,
// the tool answers with JSON: its result, or a tool error with a known code.
// It never fails the call or panics.
func FuzzToolArguments(f *testing.F) {
	s := goldenServer(f)
	argNames := toolArgNames(f, s)
	// The seeds set one argument at a time: every argument of every golden
	// call, to null and to each number below.
	for i, gc := range goldenCalls {
		names := argNames[gc.call.Name]
		require.NotEmpty(f, names, gc.call.Name)
		f.Add(uint8(i), uint8(0), uint8(4), 0.0, "", false, uint8(0), uint8(0), 0.0)
		for arg := range names {
			for _, num := range []float64{-1, 0, 1.5, 501, 1e18, -1e308} {
				f.Add(uint8(i), uint8(arg), uint8(0), num, "x", false, uint8(0), uint8(0), 0.0)
			}
			f.Add(uint8(i), uint8(arg), uint8(4), 0.0, "", false, uint8(0), uint8(0), 0.0)
		}
	}
	codes := []ErrorCode{ErrCodeResourceNotFound, ErrCodeRBACDenied, ErrCodeInvalidArgument, ErrCodeTimeout, ErrCodeResponseTooLarge, ErrCodeObjectChanged}
	f.Fuzz(func(t *testing.T, call, arg, kind uint8, num float64, str string, second bool, arg2, kind2 uint8, num2 float64) {
		gc := goldenCalls[int(call)%len(goldenCalls)].call
		names := argNames[gc.Name]
		args := map[string]any{}
		for k, v := range gc.Arguments {
			args[k] = v
		}
		set := map[string]any{names[int(arg)%len(names)]: fuzzValue(kind, num, str)}
		if name := names[int(arg2)%len(names)]; second {
			if _, ok := set[name]; !ok {
				set[name] = fuzzValue(kind2, num2, str)
			}
		}
		for name, v := range set {
			args[name] = v
		}
		msg, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call",
			"params": map[string]any{"name": gc.Name, "arguments": args}})
		if err != nil {
			return // NaN and infinities have no JSON form, so no client can send them
		}
		// The call sends every value that was set, as it was set.
		var sent struct {
			Params struct {
				Arguments map[string]json.RawMessage `json:"arguments"`
			} `json:"params"`
		}
		require.NoError(t, json.Unmarshal(msg, &sent))
		for name, v := range set {
			want, err := json.Marshal(v)
			require.NoError(t, err)
			require.Contains(t, sent.Params.Arguments, name)
			require.JSONEq(t, string(want), string(sent.Params.Arguments[name]), name)
		}

		b, err := json.Marshal(s.HandleMessage(WithDefaultNamespace(context.Background(), goldenNamespace), msg))
		require.NoError(t, err)
		var resp struct {
			Result *struct {
				Content []struct {
					Text string `json:"text"`
				} `json:"content"`
				IsError bool `json:"isError"`
			} `json:"result"`
			Error json.RawMessage `json:"error"`
		}
		require.NoError(t, json.Unmarshal(b, &resp))
		require.Nil(t, resp.Error, "%s %s: %s", gc.Name, msg, b)
		require.NotNil(t, resp.Result, "%s %s: %s", gc.Name, msg, b)
		require.Len(t, resp.Result.Content, 1)
		text := []byte(resp.Result.Content[0].Text)
		require.True(t, json.Valid(text), "%s %s: the answer is not JSON: %s", gc.Name, msg, text)
		if resp.Result.IsError {
			var e ToolError
			require.NoError(t, json.Unmarshal(text, &e))
			require.Contains(t, codes, e.Code, "%s %s: %s", gc.Name, msg, text)
		}
	})
}
