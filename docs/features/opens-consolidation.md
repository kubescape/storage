# Consolidation of file open paths

> Status: **implemented** in `dynamicpathdetector.AnalyzeOpens`, which
> `DeflateContainerProfileSpec` calls.

## What it does

`AnalyzeOpens` collapses the file paths of a profile by threshold. The result can
hold both a pattern (`/etc/⋯`) and literal paths that the pattern already covers
(`/etc/passwd`). `consolidateOpens` then removes the covered literals and merges
their flags into the pattern.

- Patterns always stay. A path is a pattern if it contains `⋯` or `*`.
- Paths in the SBOM set always stay.
- If several patterns cover a literal, the longest pattern receives its flags.
  Alphabetical order breaks a tie.
- `CompareDynamic` decides what "covered" means. The runtime matcher uses the
  same function.

## How the lookup works

Comparing every literal with every pattern makes the cost grow with the square of
the profile size. `openPatternIndex` avoids this. It is a trie of path segments:

- A pattern without a `*` segment is stored at the node where it ends.
- A pattern with a `*` segment is stored at the node before its first `*`.
- A lookup follows the literal segment and the `⋯` segment at each level, and
  collects the patterns stored on the way.

The index only narrows the search. `CompareDynamic` still confirms each candidate,
so the index must never miss a pattern that `CompareDynamic` accepts.
`TestConsolidateOpens_MatchesScan` checks this against a full scan. If you change
the matching rules, check that `openPatternIndex` still follows them.

Patterns that share the same segments before a `*` are all candidates for the
paths below that node. Many such patterns make the lookup slower.

## Cost

`BenchmarkConsolidateOpens` on an Apple laptop:

| Opens | Full scan | Index |
|---|---|---|
| 5,000 | 42 ms | 1.5 ms |
| 15,000 | 312 ms | 3.0 ms |
| 40,000 | 2,102 ms | 9.0 ms |
