# Read-only MCP endpoint for in-cluster agents

## Summary

Storage can serve a read-only [MCP](https://modelcontextprotocol.io) endpoint,
so an AI agent running in the cluster can read Kubescape's results
(vulnerabilities, SBOMs, configuration scans, container profiles) with its own
ServiceAccount. The endpoint is the `mcp` connect subresource of the
`mcpservers` resource in `spdx.softwarecomposition.kubescape.io`:

```
POST /apis/spdx.softwarecomposition.kubescape.io/v1beta1/namespaces/{namespace}/mcpservers/default/mcp
```

The agent calls kube-apiserver, not the storage Service. kube-apiserver
authenticates the caller, checks RBAC and API Priority and Fairness, and
forwards the call to storage. Storage then checks every read a tool makes
against the caller's RBAC. The endpoint is off by default.

Design: [storage-mcp-endpoint.md](https://github.com/kubescape/designs-and-proposals/blob/main/proposals/storage-mcp-endpoint.md).

## Enabling it

With the kubescape-operator chart:

```yaml
storage:
  mcp:
    enabled: true            # serve the endpoint
    readerClusterRoles: true # create the two ClusterRoles below (default)
```

Without the chart, set `"mcp": {"enabled": true}` in storage's `config.json`.

## Granting access

An agent needs two kinds of permission:

1. `create` and `get` on `mcpservers/mcp` in the namespace of the URL.
   kube-apiserver checks these before it forwards the call. An MCP call is a
   `POST` (`create`). Clients built on the MCP TypeScript SDK, such as Gemini
   CLI, also open an optional `GET` stream after they connect: storage answers
   it with 405, which they accept, but without `get` kube-apiserver answers 403
   and the client disconnects before it lists the tools.
2. `get` and `list` on the resources a tool reads, in each namespace it reads.
   Storage checks this for every read with a SubjectAccessReview.

The chart creates two ClusterRoles for this:

| ClusterRole | Grants |
|---|---|
| `kubescape-mcp-reader` | `create`, `get` on `mcpservers/mcp`; `get`, `list` on `vulnerabilitymanifests`, `workloadconfigurationscans` and `workloadconfigurationscansummaries` |
| `kubescape-mcp-runtime-reader` | `get`, `list` on `containerprofiles`, `generatednetworkpolicies` and `sbomsyfts` (runtime behaviour and full package inventories, so bound separately) |

Bind them with RoleBindings, one per namespace the agent may use. For an agent
running as `demo/agent` that calls the endpoint in `demo` and reads Kubescape's
results in `kubescape`:

```sh
kubectl -n demo create rolebinding agent-mcp --clusterrole=kubescape-mcp-reader --serviceaccount=demo:agent
kubectl -n kubescape create rolebinding agent-mcp --clusterrole=kubescape-mcp-reader --serviceaccount=demo:agent
# only if the agent should see SBOMs, container profiles and the network policies made from them:
kubectl -n kubescape create rolebinding agent-mcp-runtime --clusterrole=kubescape-mcp-runtime-reader --serviceaccount=demo:agent

kubectl auth can-i create mcpservers.spdx.softwarecomposition.kubescape.io --subresource=mcp -n demo --as=system:serviceaccount:demo:agent
```

Vulnerability manifests and SBOMs are stored in Kubescape's namespace (usually
`kubescape`). Configuration scans, container profiles and generated network
policies are in the namespace of the workload.

## Calling it

The endpoint speaks MCP's streamable HTTP transport, stateless and without
streaming: every JSON-RPC request is one `POST` with one JSON answer. Any MCP
client that supports streamable HTTP works with three settings:

- **URL:** the kube-apiserver address plus the path above. In a pod that is
  `https://kubernetes.default.svc/apis/spdx.softwarecomposition.kubescape.io/v1beta1/namespaces/<namespace>/mcpservers/default/mcp`.
- **Header:** `Authorization: Bearer <ServiceAccount token>`. In a pod, the
  projected token at `/var/run/secrets/kubernetes.io/serviceaccount/token`.
- **CA:** the cluster CA, so the client trusts kube-apiserver's certificate. In
  a pod it is `/var/run/secrets/kubernetes.io/serviceaccount/ca.crt`.

The `{namespace}` in the URL only decides where the `create` permission is
checked; a tool's `namespace` argument defaults to it.

With curl:

```sh
API=https://kubernetes.default.svc
URL=$API/apis/spdx.softwarecomposition.kubescape.io/v1beta1/namespaces/demo/mcpservers/default/mcp
SA=/var/run/secrets/kubernetes.io/serviceaccount
curl -sS --cacert $SA/ca.crt -H "Authorization: Bearer $(cat $SA/token)" \
  -H "Content-Type: application/json" -H "Accept: application/json, text/event-stream" \
  "$URL" -d '{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"list_vulnerabilities_in_manifest",
  "arguments":{"namespace":"kubescape","manifest_name":"nginx-32fdf9","min_severity":"Critical","limit":2}}}'
```

The tool's answer is JSON text in `result.content[0].text`, for example
`{"total":72,"returned":2,"truncated":true,"next_offset":2,"vulnerabilities":[...]}`.

With [Gemini CLI](https://github.com/google-gemini/gemini-cli) from a laptop
(`.gemini/settings.json`; `NODE_EXTRA_CA_CERTS` points at the cluster CA,
and the token comes from `kubectl -n demo create token agent`):

```json
{
  "mcpServers": {
    "kubescape": {
      "httpUrl": "https://127.0.0.1:6443/apis/spdx.softwarecomposition.kubescape.io/v1beta1/namespaces/demo/mcpservers/default/mcp",
      "headers": { "Authorization": "Bearer $KUBESCAPE_MCP_TOKEN" }
    }
  }
}
```

## Tools

All tools only read. The `namespace` argument defaults to the namespace in the
URL.

| Tool | Arguments (required in bold) | Reads |
|---|---|---|
| `list_vulnerability_manifests` | `namespace`, `level` (`image`, `workload` or `both`), `limit`, `continue` | `vulnerabilitymanifests` |
| `list_vulnerabilities_in_manifest` | **`manifest_name`**, `namespace`, `min_severity`, `fixable_only`, `loaded_only`, `include_details`, `limit`, `offset` | `vulnerabilitymanifests` |
| `list_vulnerability_matches_for_cve` | **`manifest_name`**, **`cve_id`**, `namespace`, `limit`, `offset` | `vulnerabilitymanifests` |
| `list_sboms` | `namespace`, `limit`, `continue` | `sbomsyfts` |
| `list_sbom_packages` | **`sbom_name`**, `namespace`, `name`, `package_type`, `limit`, `offset` | `sbomsyfts` |
| `list_configuration_security_scan_manifests` | `namespace`, `limit`, `continue` | `workloadconfigurationscans` |
| `get_configuration_security_scan_manifest` | **`manifest_name`**, `namespace`, `status`, `min_severity`, `summary`, `control_id`, `limit`, `offset` | `workloadconfigurationscans` |
| `list_configuration_security_scan_summaries` | `namespace`, `min_severity`, `limit`, `continue` | `workloadconfigurationscansummaries` |
| `failing_resources_by_control` | **`control_id`**, `namespace`, `kind`, `limit` | `workloadconfigurationscansummaries` |
| `list_container_profiles` | `namespace`, `limit`, `continue` | `containerprofiles` |
| `get_container_profile` | **`profile_name`**, `namespace`, `section`, `container`, `limit`, `offset` | `containerprofiles` |
| `list_generated_network_policies` | `namespace`, `limit`, `offset` | `generatednetworkpolicies` |
| `get_generated_network_policy` | **`policy_name`**, `namespace` | `generatednetworkpolicies` |

`list_vulnerabilities_in_manifest` starts its answer with `counts` of every
entry in the manifest by severity and fixable, before `min_severity` and
`fixable_only`. When the answer is truncated, `narrow_with` gives, for each
stricter filter, how many entries it would leave, for example
`{"min_severity": {"Critical": 3, "High": 5}, "fixable_only": 4}`. An agent
should narrow with those rather than page: every page it reads stays in its
context.

Every successful `list_vulnerabilities_in_manifest` response also includes
`vulnerability_summary`, with the same fields as the Kubescape CLI's MCP server.
Each CVE and affected package pair counts once.

- `whole_total` (`counts.all`), `fixable_count` (`counts.fixable`) and
  `severity_counts` cover all entries before filtering. Severity keys are
  lowercase and include zero counts for the five known levels. `unknown`
  appears only when at least one entry has an unclassified severity.
- `filtered_total` (`total`) counts entries after applying `min_severity`,
  `fixable_only` and `loaded_only`, before pagination.
- `returned` counts entries on this page. It can be zero even when
  `filtered_total` is positive.

A workload's filtered report (`list_vulnerability_manifests` with `level`
`workload`) holds only the vulnerabilities in packages loaded at runtime. For
one, `list_vulnerabilities_in_manifest` also reads the full report of the same
image (the report with the same `kubescape.io/image-id` that belongs to no
workload) and:

- counts every vulnerability of the image, with how many are `loaded`, overall
  and per severity;
- marks each entry `loaded`: `yes` (in the filtered report), `no` (not in it,
  and the report was made from the container's complete profile) or
  `unknown` (otherwise). The report was made from a complete profile when it
  has `kubescape.io/completion: complete` (the container was watched from its
  start) and `kubescape.io/profile-status: completed` (the profile had
  finished learning when kubevuln made the report); `profiling_complete` in
  `runtime` says which. The completion alone is not enough: node-agent sets
  it as soon as it starts watching, and kubevuln makes filtered reports while
  the profile is still learning (`ready`). Reports without the profile status
  give `unknown`. A package is matched by name, version, type and PURL, so
  two packages that differ only in their PURL (`org.first:parser` and
  `org.second:parser` in Maven) are told apart. The CVE is not compared: one
  that only the image's report lists, for a package the filtered report names,
  is `yes`. The two reports can come from different scans, because kubevuln
  renews the image's report when its scanner or vulnerability database changes
  and a workload's report when the workload is scanned again. When their
  `spec.metadata.tool` `version` or `databaseVersion` differ, a package the
  filtered report does not name is `unknown`, not `no`: it may be loaded and
  have had no vulnerability at the time. When the filtered report names
  the same package under a PURL that the image's report does not have, or
  only one of the reports has a PURL, the entry is `unknown`: the reports may
  come from scans that write the PURL differently;
- names both reports in `runtime`, with a `note` when the image's report is
  not stored or the caller cannot list reports (the answer then has only the
  loaded vulnerabilities), or when the two reports come from different scans.

`loaded_only` defaults to `true` there. The default response includes
vulnerabilities marked as loaded, including CVEs found only in the image's
report for a package matched in the filtered workload report.
`loaded_only: false` also lists the image's other vulnerabilities. On any other
report, `loaded_only: true` fails with a message that points to the workload
reports. The `object_version` of such an answer covers both reports, so a
rescan of either fails the next page with `OBJECT_CHANGED`. Finding the image's
report needs `list` on `vulnerabilitymanifests`, which `kubescape-mcp-reader`
grants.

`list_*` tools return one page; pass the returned `continue` (or
`next_offset` as `offset`) to get the next one. The tools that page with
`continue` return up to 100 objects; a lower `limit` gives smaller pages.
`get_configuration_security_scan_manifest` returns the whole scan by default;
with `summary` it returns only each control's ID, name, severity and status, a
page at a time, and with `control_id` one control and a page of its paths (what failed and how
to fix it, with the rule that reported it and its status; a rule with no paths is one entry). `get_container_profile`
returns the whole profile by default; with `section` (`execs`, `opens`,
`syscalls`, `capabilities`, `endpoints`, `identifiedCallStacks`, `ingress` or
`egress`) it returns one list of the profile, a page at a time. A profile
written by a user can describe several containers (`containers`,
`initContainers`, `ephemeralContainers`); the section answer lists them, and
`container` (a name, or `group/name`) reads one of them. The tool names
are the ones `kubescape mcpserver` uses for the same data.

Kubescape stores the full configuration scans that
`get_configuration_security_scan_manifest` reads only when continuous scanning
is on (`capabilities.continuousScan: enable`; the chart's default is
`disable`). It stores a summary of each scan on every install:
`list_configuration_security_scan_summaries` lists them, with each resource's
failed controls (ID and severity, most severe first) and its number of controls
by status. With `min_severity`, a page can be empty while `continue` is set.

`failing_resources_by_control` answers "which resources fail control C-0016?"
from the same summaries, so it works on a default install. It reads every
summary in the namespace and starts its answer with counts over every resource
whose summary includes the control (`scanned`, `by_status`, and
`failed_by_kind`), then lists up to `limit` failing resources (default 50,
maximum 500), sorted by kind, namespace and name. With `kind` it lists only one
kind; the counts stay over every kind. When the answer is truncated and the
failing resources are of several kinds, `narrow_with.kind` gives how many each
kind would leave. A control that no summary in the namespace includes is
answered with zero counts and a `note`: check the control ID, and the namespace
(summaries of cluster-scoped and RBAC resources are in Kubescape's own
namespace). A summary rewritten while the tool reads (a rescan) is counted
once, with what it said last.

`list_generated_network_policies` and `get_generated_network_policy` read the
NetworkPolicy storage suggests for each workload: it allows only the traffic in
the workload's container profiles, so it is only as complete as what the
workload did while it was profiled. A workload has no policy while one of its
container profiles is not learning or completed, for example because it is too
large: the policy would block that container's traffic. A profile kept from an
earlier revision counts too, since storage does not know which revisions are
running. The list gives each policy's workload and its number of ingress and
egress rules; the get returns the policy, ready to review and apply, and `known_servers`, the addresses in it that storage could
name. When a direction has no rules (storage writes that for a workload that
had no such traffic while profiled), `notes` says that this policy allows no
traffic in that direction: once applied, that traffic is blocked unless another
NetworkPolicy that selects the workload's pods allows it, since Kubernetes
allows what any of them allows. Storage makes the policies on every read and does not page them, so the
list tool sorts them by name and pages them with `limit` (default 100, maximum
500) and `offset`, so that a change in the order storage returns them in does
not skip or repeat a policy. The
tools are there when storage serves `generatednetworkpolicies`, which it does
unless `disableVirtualCRDs` is set. Nothing is applied to the cluster.

The tools that page through one object with `offset` return its
`object_version` (its UID and resourceVersion). Pass it back with the next
`offset`: if the object changed in between, for example because Kubescape
rescanned the image, the call fails with `OBJECT_CHANGED` instead of returning
a page of the new version, and the caller starts again from offset 0. With
`include_details`, a vulnerability whose fix comes from another record than its
severity also names that record's `fix_data_source`.

## Limits

Every tool call is bounded, so one call cannot hold storage or flood the
agent's context:

| Setting in `config.json` | Default | What it bounds |
|---|---|---|
| `mcp.callTimeout` | `20s` | The work of one tool call |
| `mcp.maxResponseBytes` | `262144` (256 KiB) | The text of one tool result |

```json
"mcp": {"enabled": true, "callTimeout": "30s", "maxResponseBytes": 524288}
```

The deadline is on the tool's work, not on the HTTP request, so the agent
always gets an answer: a `TIMEOUT` tool error when the time is up. A result
above the cap is replaced by a `RESPONSE_TOO_LARGE` tool error with its size
and how to ask that tool for less; every tool has a way to a smaller answer,
including for its first page. With `"maxResponseBytes": 65536`, asking
for 100 vulnerabilities with their details gives:

```json
{"code":"RESPONSE_TOO_LARGE","message":"the result is 71294 bytes, more than the 65536 this endpoint returns; lower limit and page with offset, leave include_details off, or filter with min_severity or fixable_only. A cluster admin can raise storage's mcp.maxResponseBytes","details":{"bytes":71294,"hint":"lower limit and page with offset, leave include_details off, or filter with min_severity or fixable_only","max_bytes":65536}}
```

A call that times out is still in the audit log, with `"result":"TIMEOUT"`. An
access check that was still running when the deadline passed is logged with
`"pending":true`, and its decision is logged on its own line when it arrives;
nothing is read after the deadline.

Request bodies are limited to 64 KiB.

## Admission limit

MCP calls have their own slots in front of storage, so agents cannot use up
the capacity node-agent and kubevuln need for writes:

| Setting in `config.json` | Default | What it bounds |
|---|---|---|
| `mcp.maxRunning` | `1` | MCP calls running at once |
| `mcp.maxWaiting` | `10` | More calls waiting for a free slot |
| `mcp.maxWait` | `30s` | How long a call waits for a slot |

```json
"mcp": {"enabled": true, "maxRunning": 4, "maxWaiting": 20, "maxWait": "10s"}
```

A call that finds every slot and waiting place taken, or that waits longer
than `mcp.maxWait`, gets HTTP 429 with `Retry-After: 1`. MCP calls never hold a
slot of storage's global limiter (`rateLimitTotal`), and every other request
goes to that limiter as before.

MCP calls also go through the `mcpservers` kind queue when the queue manager is
on (the operator chart turns it on). Storage sizes that queue from
`mcp.maxRunning`, so raising `mcp.maxRunning` is enough; set
`kindQueues.mcpservers` only to override it.

## Errors

| What happened | What the caller gets |
|---|---|
| No `create` on `mcpservers/mcp` in the URL's namespace | HTTP 403 from kube-apiserver |
| A `GET` (the optional stream) | HTTP 405 from storage, or 403 from kube-apiserver without `get` |
| The call did not come through kube-apiserver, or is anonymous | HTTP 401 from storage |
| Request body over 64 KiB | HTTP 413 |
| No free slot within the admission limit | HTTP 429 with `Retry-After: 1` |
| A tool read the caller may not do | tool error `RBAC_DENIED`, with kube-apiserver's reason |
| The object does not exist | tool error `RESOURCE_NOT_FOUND` |
| A bad argument | tool error `INVALID_ARGUMENT` |
| The call took longer than `mcp.callTimeout` | tool error `TIMEOUT` |
| The result is above `mcp.maxResponseBytes` | tool error `RESPONSE_TOO_LARGE`, with a hint to page or filter |
| The object changed since the `object_version` the call gave | tool error `OBJECT_CHANGED`, with the new `object_version` |

A tool error is a normal MCP result with `isError: true` and the code and
message as JSON text, so the agent can read it and try again.

## Audit

kube-apiserver's audit log has the `create mcpservers/mcp` request. Storage adds
one log line per tool call with the caller, the tool, every read it checked and
why it was allowed or denied, the duration, the response size and the result:

```json
{"level":"info","msg":"mcp tool call","user":"system:serviceaccount:demo:agent","tool":"list_vulnerabilities_in_manifest","namespace":"demo","reads":[{"verb":"get","resource":"vulnerabilitymanifests","namespace":"kubescape","name":"nginx-32fdf9","allowed":true,"reason":"RBAC: allowed by RoleBinding \"demo-agent-kubescape-mcp-reader/kubescape\" of ClusterRole \"kubescape-mcp-reader\" to ServiceAccount \"agent/demo\""}],"duration":"26.623595ms","responseBytes":592,"result":"ok"}
```

## Metrics

On storage's `/metrics`:

| Metric | Type | Labels | What it counts |
|---|---|---|---|
| `storage_mcp_tool_calls_total` | counter | `tool`, `result` | Tool calls; `result` is `ok`, the tool error code (for example `RBAC_DENIED` or `TIMEOUT`), or `error` |
| `storage_mcp_tool_call_duration_seconds` | histogram | `tool` | How long tool calls take |
| `storage_mcp_tool_response_bytes` | histogram | `tool` | Size of the tool results' text |
| `storage_mcp_tool_truncated_total` | counter | `tool` | Answers that hold only part of the result: `truncated: true`, or a `continue` token for the next page. Compared with `storage_mcp_tool_calls_total{result="ok"}`, it shows a tool whose default is too big, or an agent that pages instead of narrowing. |
| `storage_mcp_access_checks_total` | counter | `decision`, `cache` | Access checks of the reads tool calls make: `allowed`, `denied` or `error`; `hit` when the cache answered, `miss` when it did not: a SubjectAccessReview was sent, or the check failed before one could be |
| `storage_mcp_admission_running` | gauge | | Calls running inside the admission limit |
| `storage_mcp_admission_waiting` | gauge | | Calls waiting for a slot |
| `storage_mcp_admission_wait_seconds` | histogram | | How long calls waited for a slot, admitted or not |
| `storage_mcp_admission_rejected_total` | counter | `reason` | Calls refused before the endpoint: `not_front_proxy` (401), `queue_full`, `wait_timeout` (429), `caller_gone` |

Access checks are cached for 10 seconds, allowed or denied. A `miss` is one
check that sent a SubjectAccessReview to kube-apiserver, however many times it
was retried; k8s.io/apiserver's `apiserver_delegated_authz_request_total` counts
every attempt and `apiserver_delegated_authz_request_duration_seconds` their
latency.

A cached answer is for one caller with one token: a ServiceAccount token's
credential ID is part of the review. An agent that reuses its token gets cache
hits; one that requests a new token for every call sends a review for every
read.

## Kagent

Kagent's `RemoteMCPServer` can point at the URL above. As of Kagent v1.0.0 its
TLS settings only have `disableVerify` and no way to trust the cluster CA, so
it cannot verify kube-apiserver's certificate yet.

## Tests

- `pkg/mcp/endpoint/endpoint_test.go`: calls not forwarded by kube-apiserver
  and anonymous calls refused, the access check of every read for each kind,
  and the request body limit.
- `pkg/mcp/endpoint/limits_test.go`: the call deadline, the response cap, and
  access checks cut by the deadline.
- `pkg/mcp/endpoint/admission_test.go`: the admission limit's slots, waiting
  places, wait timeout and 429.
- `pkg/config/config_test.go` (`TestMCPKindQueue`): the `mcpservers` kind queue
  follows `mcp.maxRunning`.
- `pkg/mcp/endpoint/metrics_test.go`: tool calls and access checks are counted.
- `pkg/mcp/tools/*_test.go`: each tool's arguments, paging, filters and errors;
  `golden_test.go` pins the tool list and each tool's output.
