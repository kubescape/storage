package dynamicpathdetector

import (
	"maps"
	"slices"
	"strings"

	mapset "github.com/deckarep/golang-set/v2"
	types "github.com/kubescape/storage/pkg/apis/softwarecomposition"
)

func AnalyzeOpens(opens []types.OpenCalls, analyzer *PathAnalyzer, sbomSet mapset.Set[string]) ([]types.OpenCalls, error) {
	if opens == nil {
		return nil, nil
	}

	if sbomSet == nil {
		sbomSet = mapset.NewThreadUnsafeSet[string]()
	}

	dynamicOpens := make(map[string]types.OpenCalls)
	// add records the open under path, merging its flags into an entry
	// already recorded there, so a path seen more than once keeps them all.
	add := func(path string, flags []string) {
		if existing, ok := dynamicOpens[path]; ok {
			existing.Flags = mapset.Sorted(mapset.NewThreadUnsafeSet(slices.Concat(existing.Flags, flags)...))
			dynamicOpens[path] = existing
			return
		}
		dynamicOpens[path] = types.OpenCalls{Path: path, Flags: flags}
	}
	for _, open := range opens {
		_, _ = AnalyzeOpen(open.Path, analyzer)
	}

	for i := range opens {
		// sbomSet files have to be always present in the dynamicOpens
		if sbomSet.ContainsOne(opens[i].Path) {
			add(opens[i].Path, opens[i].Flags)
			continue
		}

		result, err := AnalyzeOpen(opens[i].Path, analyzer)
		if err != nil {
			continue
		}

		add(result, opens[i].Flags)
	}

	result := slices.SortedFunc(maps.Values(dynamicOpens), func(a, b types.OpenCalls) int {
		return strings.Compare(a.Path, b.Path)
	})

	return consolidateOpens(result, sbomSet), nil
}

// consolidateOpens drops any literal Open whose path is already covered
// by a wildcard / dynamic-identifier sibling in the same result set, and
// merges the dropped entry's Flags into that sibling. This is a
// post-trie cleanup pass: AnalyzeOpens may emit both a collapsed pattern
// (e.g. /etc/⋯) AND the original literals (/etc/passwd) when only some
// children at that node hit threshold. Without this pass, downstream
// matchers see both forms and the literal acts as redundant noise.
//
// Two invariants:
//
//  1. Patterns are always preserved — if a path contains either
//     WildcardIdentifier or DynamicIdentifier it counts as a pattern
//     and is never absorbed.
//  2. SBOM-listed paths are always preserved — they are part of the
//     image's manifest and must remain identifiable on their own,
//     even if a wildcard pattern would otherwise cover them.
//
// Subsumption check uses the same CompareDynamic the runtime matcher
// (CEL `ap.was_opened`) uses, so both sides agree on what "covered"
// means at every depth.
//
// Each literal is compared only with the patterns that openPatternIndex returns
// for it. Comparing it with every pattern makes the cost grow with the square of
// the profile size, which takes seconds of CPU above ~30k entries.
func consolidateOpens(opens []types.OpenCalls, sbomSet mapset.Set[string]) []types.OpenCalls {
	if len(opens) <= 1 {
		return opens
	}

	isPattern := make([]bool, len(opens))
	// Sorted slice of pattern indices, longest-path-first. Order matters:
	// when two patterns both cover the same literal, the more specific
	// (longer) one wins so folded Flags land deterministically. With ties,
	// the input's existing sort (alphabetical by Path) breaks them.
	patternOrder := make([]int, 0, len(opens))
	for i, o := range opens {
		if strings.Contains(o.Path, WildcardIdentifier) || strings.Contains(o.Path, DynamicIdentifier) {
			isPattern[i] = true
			patternOrder = append(patternOrder, i)
		}
	}
	if len(patternOrder) == 0 {
		return opens
	}
	slices.SortFunc(patternOrder, func(a, b int) int {
		if d := len(opens[b].Path) - len(opens[a].Path); d != 0 {
			return d
		}
		return strings.Compare(opens[a].Path, opens[b].Path)
	})

	index := newOpenPatternIndex()
	for rank, pi := range patternOrder {
		index.add(opens[pi].Path, rank)
	}

	keep := make([]bool, len(opens))
	for i := range opens {
		keep[i] = true
	}

	for i, o := range opens {
		if isPattern[i] {
			continue // patterns always survive
		}
		if sbomSet != nil && sbomSet.ContainsOne(o.Path) {
			continue // SBOM paths always survive
		}
		for _, rank := range index.candidates(o.Path) {
			pi := patternOrder[rank]
			if CompareDynamic(opens[pi].Path, o.Path) {
				// `o` is subsumed by the pattern at pi — fold its Flags
				// into the pattern entry so all observed access modes
				// remain represented.
				opens[pi].Flags = mapset.Sorted(mapset.NewThreadUnsafeSet(slices.Concat(opens[pi].Flags, o.Flags)...))
				keep[i] = false
				break
			}
		}
	}

	out := make([]types.OpenCalls, 0, len(opens))
	for i, o := range opens {
		if keep[i] {
			out = append(out, o)
		}
	}
	return out
}

// openPatternIndex finds the patterns that can cover a path without comparing
// the path with every pattern. It is a trie of path segments.
//
// It only narrows the search: the caller confirms each candidate with
// CompareDynamic, which stays the single definition of "covered". The index must
// therefore never miss a pattern that CompareDynamic accepts.
type openPatternIndex struct {
	root *openPatternNode
}

type openPatternNode struct {
	children map[string]*openPatternNode
	// ends holds the ranks of the patterns that end at this node.
	ends []int
	// wildcards holds the ranks of the patterns whose first `*` segment follows
	// this node. The rest of such a pattern is not indexed.
	wildcards []int
}

func newOpenPatternIndex() *openPatternIndex {
	return &openPatternIndex{root: &openPatternNode{}}
}

// add indexes a pattern under its rank. A lower rank is a preferred pattern.
func (x *openPatternIndex) add(pattern string, rank int) {
	// CompareDynamic matches the collapsed form of these patterns. Collapsing
	// also merges repeated slashes, so it can change the segments before the `*`.
	if countStarSegments(pattern) >= 2 {
		pattern = collapseConsecutiveStars(pattern)
	}
	node := x.root
	for pos := 0; pos < len(pattern); {
		var segment string
		segment, pos = segAt(pattern, pos)
		if segment == WildcardIdentifier {
			node.wildcards = append(node.wildcards, rank)
			return
		}
		child, ok := node.children[segment]
		if !ok {
			child = &openPatternNode{}
			if node.children == nil {
				node.children = make(map[string]*openPatternNode)
			}
			node.children[segment] = child
		}
		node = child
	}
	node.ends = append(node.ends, rank)
}

// candidates returns the ranks of the patterns that can cover path, preferred
// pattern first.
func (x *openPatternIndex) candidates(path string) []int {
	ranks := x.root.collect(path, 0, nil)
	slices.Sort(ranks)
	return ranks
}

func (n *openPatternNode) collect(path string, pos int, ranks []int) []int {
	ranks = append(ranks, n.wildcards...)
	if pos >= len(path) {
		return append(ranks, n.ends...)
	}
	segment, next := segAt(path, pos)
	if child, ok := n.children[segment]; ok {
		ranks = child.collect(path, next, ranks)
	}
	if child, ok := n.children[DynamicIdentifier]; ok && segment != DynamicIdentifier {
		ranks = child.collect(path, next, ranks)
	}
	return ranks
}

func AnalyzeOpen(path string, analyzer *PathAnalyzer) (string, error) {
	return analyzer.AnalyzePath(path, "opens")
}
