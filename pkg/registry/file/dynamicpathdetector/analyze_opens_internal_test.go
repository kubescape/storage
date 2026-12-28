package dynamicpathdetector

import (
	"fmt"
	"math/rand"
	"slices"
	"strings"
	"testing"

	mapset "github.com/deckarep/golang-set/v2"
	types "github.com/kubescape/storage/pkg/apis/softwarecomposition"
	"github.com/stretchr/testify/require"
)

// consolidateOpensByScan is the reference for consolidateOpens: it compares
// every literal with every pattern, most specific pattern first.
func consolidateOpensByScan(opens []types.OpenCalls, sbomSet mapset.Set[string]) []types.OpenCalls {
	isPattern := func(p string) bool {
		return strings.Contains(p, WildcardIdentifier) || strings.Contains(p, DynamicIdentifier)
	}
	var order []int
	for i, o := range opens {
		if isPattern(o.Path) {
			order = append(order, i)
		}
	}
	slices.SortFunc(order, func(a, b int) int {
		if d := len(opens[b].Path) - len(opens[a].Path); d != 0 {
			return d
		}
		return strings.Compare(opens[a].Path, opens[b].Path)
	})
	dropped := map[int]bool{}
	for i, o := range opens {
		if isPattern(o.Path) || (sbomSet != nil && sbomSet.ContainsOne(o.Path)) {
			continue
		}
		for _, pi := range order {
			if CompareDynamic(opens[pi].Path, o.Path) {
				opens[pi].Flags = mapset.Sorted(mapset.NewThreadUnsafeSet(slices.Concat(opens[pi].Flags, o.Flags)...))
				dropped[i] = true
				break
			}
		}
	}
	out := make([]types.OpenCalls, 0, len(opens))
	for i, o := range opens {
		if !dropped[i] {
			out = append(out, o)
		}
	}
	return out
}

func cloneOpens(opens []types.OpenCalls) []types.OpenCalls {
	out := slices.Clone(opens)
	for i := range out {
		out[i].Flags = slices.Clone(out[i].Flags)
	}
	return out
}

// TestConsolidateOpens_MatchesScan checks that the indexed lookup folds every
// literal into the same pattern as the full scan. The small alphabet makes
// overlapping patterns, repeated `*`, empty segments and trailing slashes common.
func TestConsolidateOpens_MatchesScan(t *testing.T) {
	segments := []string{"a", "a", "b", "b", "c", DynamicIdentifier, WildcardIdentifier, "", "a*", "x" + DynamicIdentifier}
	flags := []string{"O_RDONLY", "O_WRONLY", "O_CREAT", "O_CLOEXEC"}
	rng := rand.New(rand.NewSource(1))
	folded := 0
	for i := range 20000 {
		paths := mapset.NewThreadUnsafeSet[string]()
		for range 2 + rng.Intn(20) {
			parts := make([]string, 1+rng.Intn(5))
			for j := range parts {
				parts[j] = segments[rng.Intn(len(segments))]
			}
			p := strings.Join(parts, "/")
			if rng.Intn(5) > 0 {
				p = "/" + p
			}
			if rng.Intn(5) == 0 {
				p += "/"
			}
			paths.Add(p)
		}
		sbom := mapset.NewThreadUnsafeSet[string]()
		var opens []types.OpenCalls
		for _, p := range mapset.Sorted(paths) {
			opens = append(opens, types.OpenCalls{Path: p, Flags: []string{flags[rng.Intn(len(flags))], flags[rng.Intn(len(flags))]}})
			if rng.Intn(10) == 0 {
				sbom.Add(p)
			}
		}
		want := consolidateOpensByScan(cloneOpens(opens), sbom)
		got := consolidateOpens(cloneOpens(opens), sbom)
		require.Equal(t, want, got, "iteration %d, input %v, sbom %v", i, opens, sbom)
		folded += len(opens) - len(want)
	}
	require.Greater(t, folded, 10000, "the generated paths must exercise folding")
}

// TestOpenPatternIndex_ReturnsOnlyCandidates pins the point of the index: a
// literal is compared with the patterns that can cover it, not with all of them.
func TestOpenPatternIndex_ReturnsOnlyCandidates(t *testing.T) {
	index := newOpenPatternIndex()
	for i := range 1000 {
		index.add(fmt.Sprintf("/work/%d/%s/src", i, DynamicIdentifier), i)
	}
	require.Equal(t, []int{999}, index.candidates("/work/999/x/src"))
	require.Empty(t, index.candidates("/work/999/x/other"))
}

// BenchmarkConsolidateOpens uses the shape of a CI runner profile: many literal
// files, and about one collapsed directory for every 40 of them.
func BenchmarkConsolidateOpens(b *testing.B) {
	for _, size := range []int{5000, 15000, 40000} {
		opens := make([]types.OpenCalls, 0, size)
		for i := range size {
			dir := fmt.Sprintf("/home/runner/_work/repo%d/repo/services/svc%d/internal", i/4000, i/40)
			p := fmt.Sprintf("%s/pkg%d/file.go", dir, i%40)
			if i%40 == 0 {
				p = dir + "/" + DynamicIdentifier + "/testdata"
			}
			opens = append(opens, types.OpenCalls{Path: p, Flags: []string{"O_CLOEXEC", "O_RDONLY"}})
		}
		b.Run(fmt.Sprintf("indexed/%d", size), func(b *testing.B) {
			for b.Loop() {
				consolidateOpens(opens, nil)
			}
		})
		b.Run(fmt.Sprintf("scan/%d", size), func(b *testing.B) {
			for b.Loop() {
				consolidateOpensByScan(opens, nil)
			}
		})
	}
}
