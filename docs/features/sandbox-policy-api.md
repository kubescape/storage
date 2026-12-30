# Sandbox policy API foundation

`pkg/apis/sandbox/v1alpha1` defines five Kubernetes-served resources in
`kubescape.io/v1alpha1`:

| Kind | Scope | Status subresource |
| --- | --- | --- |
| `SandboxPolicy` | Namespaced | Yes |
| `ClusterSandboxPolicy` | Cluster | Yes |
| `SandboxPolicyClasses` | Cluster | No |
| `SandboxPolicyNodeStatus` | Namespaced | Yes |
| `SandboxGatewayNodeStatus` | Cluster | Yes |

These are real CRDs, **not** resources of storage's aggregated
`spdx.softwarecomposition.kubescape.io` API. Import the package and call
`v1alpha1.AddToScheme` to register its objects with a client scheme. Dynamic
Kubernetes clients can use the plural resource names in the manifests.
No existing ContainerProfile or SeccompProfile API changes are needed.

The contract follows
`shared-designs-and-docs/projects/cloud-agent-sandbox/design/sandbox-policy-crd.md`.
All five sections (`exec`, `file`, `network`, `privilege`, `identity`) and their
shared actor predicates are represented; this does **not** mean an agent
supports them yet.

## Schema and semantic boundaries

- `selector`, `selector.podSelector`, `containers` and `mode` are required.
  Empty pod selectors intentionally match all pods in the applicable namespace(s).
  A namespaced policy cannot contain `selector.namespaceSelector`: the schema
  explicitly rejects its presence instead of silently pruning it. Only a cluster
  policy requires that selector explicitly: `{}` matches all namespaces, while
  omission and null are invalid. There is no inferred agent-namespace exemption.
- Selector shape/operators are schema-validated; full native Kubernetes
  qualified-key and label-value syntax is a consumer check. Use
  `ValidateSandboxPolicySpec` / `ValidateClusterSandboxPolicySpec` before compiling
  typed policies; these call Kubernetes' own selector validator and the shared
  semantic checks. They complement, not replace, API-server schema validation.
  The API does not invent maximum selector-map/list counts to accommodate CEL
  string-pattern cost estimates.
- `containers: ["*"]` means regular containers only. Init/ephemeral container
  names must be explicit, including Kubernetes native sidecars declared in
  `initContainers`. Schema cannot inspect the selected pods to check names.
- Policy modes: `audit`, `enforce`, `off`. Rule modes: `audit`, `enforce`, or
  omission to inherit. Tripwire is an effective tier/mode reported by a consumer,
  not an authored mode. Off disables the entire policy, including rule overrides. Quote `mode: "off"`
  in YAML: YAML 1.1 tooling can otherwise interpret `off` as a boolean.
- Every present section requires an explicit default. Network defaults require
  both `egress` and `listen`; missing sections introduce no defaults or rules.
  File sections require **exactly one** of scalar `default: allow` / `default: deny`
  or `defaultByAccess`, a complete object specifying `read`, `write`, `create`,
  `delete`, `rename`, `chmod`, and `execMap`, each `allow` or `deny`. Admission
  validates both forms structurally and rejects missing, incomplete, invalid, or
  simultaneous defaults. The former object-valued `file.default` is not accepted;
  see migration below.
- Rules are map-lists keyed by `name`, conditions by `type`, and degraded entries
  by `rule`. Rule names are limited to 256 characters so status identifiers can
  remain bounded without being silently shortened.
  `ValidatePolicySpec` additionally rejects duplicate names **across sections**.
- Integer ports are schema-bounded to 1..65535. String ports must have the form
  `a-b` with at most five digits per endpoint; `ValidatePolicySpec` checks endpoint
  bounds and ordering. CIDR strings use the OpenAPI `cidr` format for baseline admission validation,
  including IPv4/IPv6 prefix bounds and required masks. The same Go function
  additionally enforces strict CIDR syntax with `netip.ParsePrefix`: Kubernetes
  1.28 format validation accepts legacy IPv4 leading zeros that the strict consumer
  check rejects. Admission and consumer validation are intentionally not identical.
  CIDR CEL validation uses `isCIDR()` only from Kubernetes 1.31 onward, whereas
  this API targets Kubernetes 1.28 or newer; no such CEL call is generated.
  Kubernetes CEL cost estimates for ordered string-port ranges would force arbitrary limits on the
  enclosing rule and port lists; those limits are not part of this design.
- As with other CRDs, unknown fields normally follow Kubernetes pruning rules.
  Authors should use strict field validation to catch misspelled predicates;
  schema acceptance alone must not be treated as a compiled-policy guarantee.
- Optional predicate booleans are pointers: absent means unconstrained, `false`
  is an explicit predicate. Lists within a predicate are ORed; fields are ANDed.
- `actor.ancestor.depth` is bounded to 1..16, matching the current exec backend's
  bounded ancestry lookup. Unsupported predicates still require consumer readiness
  reporting; schema acceptance is not a promise of runtime support.
- Privilege targets contain exactly one primitive: `syscall`, `capability`,
  `mountFsType`, or `pathClass`. `flags` may qualify `syscall` only. Independent
  hooks cannot satisfy an AND across different primitives. Use separate rules.
  Capability names use Linux names without the `CAP_` prefix, e.g. `SYS_ADMIN`.
  Identity targets contain exactly one primitive family: `path`/`pathClass`
  (which may be combined), `imds`, or `envRead`. Privilege `path`, `fromImage`,
  `fsType`, and identity `fromImage`/`fsType` are explicitly rejected, not pruned.
- Empty class names are rejected by CEL and `ValidatePolicyClasses`, including
  inline policy classes. Empty class sets are valid configuration. Resolving classes, DNS/globs,
  detecting shadowed allows, and deciding readiness/degradation are future
  consumer responsibilities. No class contents are implicitly injected by these
  API types. Inline path/destination class additions are policy-local, not a
  shared per-pod mutation affecting other matching policies. The classes example is illustrative, not a deployed built-in set.
- `kubescape.io/managed-by: armo` is metadata only. **No ownership webhook is
  included**, so this annotation does not prevent human edits. Consumers and
  backend authors must not claim single-writer protection until admission exists.
- Per-node compile counts, tiers, degradation, restart requirements, last-good/
  stale/error information, shadowed allows and hit counts live in separate
  `SandboxPolicyNodeStatus` resources. Status types do not implement writers.

### The `http` section

`spec.http` holds the rules a gateway evaluates on HTTP requests. It is
optional, and a policy without it is unchanged.

| Field | Meaning |
|---|---|
| `default` | Required. One value each for `llm`, `mcp` and `other`: `allow`, `deny` or `audit`. `audit` lets the request through and records it. |
| `defaultMode` | Optional. A mode for each default: `llm`, `mcp` and `other`, each `audit` or `enforce`. An omitted class runs at `spec.mode`, as before. Thus a `deny` default can block under an `audit` `spec.mode`, and record only under an `enforce` one. `spec.mode: "off"` still wins. A CRD without this field prunes it, so the defaults run at `spec.mode` there. |
| `onUnavailable` | `allow` or `deny`: what happens to covered traffic while the gateway cannot decide. Omitted means `allow`. |
| `rules` | `name`, `target`, `action`, and optionally `except`, `mode`, `origin`. |

A rule's `target` takes `destClass`, `host`, `llm` (`provider`, `region`,
`account`, `model`) and `mcp` (`server`, `method`). Predicates are ANDed and the
entries of a list are ORed. `llm.model` applies only to requests that carry a
model. `mcp` matches only MCP requests (JSON-RPC over streamable HTTP):
`server` is the host the request goes to and `method` the JSON-RPC method, such
as `tools/call`. In a JSON-RPC batch a deny matches when any call matches, and
an allow or an exception only when every call does.

`method`, `path` and `headers` match the request line and headers:

| Field | Entries |
|---|---|
| `method` | Uppercase HTTP methods, such as `POST`. |
| `path` | Start with `/` and hold no `?`, `#`, `%`, `\` or control characters. A trailing `/*` matches one or more segments below the prefix, not the prefix itself (`/api/*` matches `/api/v1`, not `/api`, so a deny meant for both lists `["/api", "/api/*"]`); any other `*` matches within one segment. |
| `headers` | `name` (case-insensitive) and a `value` list of patterns, both required; `*` matches any run of characters, so `value: ["*"]` only needs the header to be present. `value` is required so that pruning a misspelled key (`vaule`) cannot leave an entry that matches any value. |

The gateway compares the path after removing the query, decoding it once and
resolving `.` and `..` segments, and ignores a trailing slash. A spelling that
servers read differently (`//`, `%2F`, `\`, `;` parameters) is read every way:
a deny matches when any reading does, an allow or an exception only when every
reading does. A path it cannot read (bad percent-encoding, control bytes, `%25`)
satisfies a deny and never an allow or an exception. A deny also matches a
method, path or header value that differs only in letter case; an allow or an
exception needs the exact case. A header that appears more than once matches a
deny when any value matches, an allow or an exception only when every value
does.

A target must name at
least one predicate, and a list entry cannot be an empty string. A rule that
should match every request names a broad predicate, such as a `destClass`. The
reason is pruning: a client that does not validate fields strictly drops keys
the schema does not know, and a target made only of such keys would become `{}`
and allow every request, overriding a `deny` default.

Rules resolve like the kernel sections: a deny outside its own `except` list
wins, then an allow, then the default. An allow never cancels a deny. `except`
is valid only on a deny rule, and every exception needs at least one target
predicate, because an empty one would lift the whole deny. `mode` is per rule
and falls back to `spec.mode`; `spec.mode: "off"` turns the section off too.

Rule names are unique across the whole policy, the `http` section included,
like every other section. `ValidatePolicySpec` checks it; the schema can only
check within one section, so an object that repeats a name across sections is
accepted by admission and refused by typed callers. When one policy rule has a
kernel half and an `http` half, give the `http` half a distinct name, for
example `approvedModelProviders/confine` for `network` and
`approvedModelProviders/http-confine` for `http`.

Two things differ from the kernel sections:

- Rules have no `actor` and no `description`. `actor` is known to the schema
  as a forbidden field, so the API server rejects it. Pruning it would silently
  widen the rule. CRDs older than the `mcp` target forbid `target.mcp` the same
  way, so a cluster on an older chart rejects a policy that uses it rather than
  widening it; deliver `mcp` rules only to clusters whose chart has this CRD.
  CRDs older than `method`, `path` and `headers` forbid `target.method` but
  prune `path` and `headers`, which turns an allow on a path into an allow on
  the whole host. node-agent (and private-node-agent) decode the spec with
  unknown fields refused, so one built with an older storage refuses the whole
  object: its pods are not redirected to the gateway and no section of that
  policy is enforced (the node status says NotReady). The gateway needs the
  evaluator that reads the three fields. Deliver rules with any of them only to
  clusters whose chart ships all three: this CRD, a node-agent and
  private-node-agent built with this storage, and that gateway.
- The schema sets no defaults, so an object reads back exactly as it was
  written.

There is no list of hosts to decrypt and no passthrough list: the gateway
decrypts all TLS of a sandboxed pod, and a pod that must go direct to a
destination uses the gateway's bypass annotation instead.

`ValidatePolicySpec` checks the same rules for typed callers, including the
empty-string and empty-target checks.

## Composition and migration

Matching policies contribute a union of rules: matching deny wins, then matching
allow, then deny-by-default if any applicable section defaults to deny. This is
not most-specific-policy precedence. An allow from another policy can therefore
permit an operation otherwise blocked only by a baseline default deny; explicit
baseline denies still win. Ownership of a baseline object alone is not an
unalterable effective-policy ceiling. Enforce authoring boundaries with RBAC and,
where required, an ownership admission policy; this API adds no such webhook.

Scalar `file.default: allow` / `deny` remain wire-compatible. Experimental objects
with object-valued `file.default` must migrate that object to `file.defaultByAccess`.
Inventory existing objects with an **unstructured** client first: the old schema
could admit malformed values that break a typed list. New admission does not repair
already stored objects. Do not blindly write `defaultByAccess` while the old CRD
schema is installed: it requires `default` and may prune the new field. Plan a
staged schema/data migration, or controlled recreation of experimental objects,
with enforcement/last-good behavior reviewed for the affected consumers. Remove
or convert all old object-form and malformed entries before deploying new typed
consumers; explicitly add cluster `namespaceSelector` (use `{}` only when all
namespaces are intended) and split cross-primitive targets. No migration,
deployment, deletion, or withdrawal is performed by this API change.

## Per-node status contract (review-approved design amendment)

The original design embeds `status.nodes` in each policy. The author explicitly
selected separate node-status resources during PR review instead: the shared
object would grow as nodes × rules and eventually prevent status updates.
Neither policy kind now contains a node list or per-node data. Its status keeps
only `observedGeneration`, bounded conditions, `lastAggregated`, and `nodeSummary`
counts (`total`, `reporting`, `ready`, `degraded`, `stale`). Adding cluster nodes
creates independent report objects, not a larger shared policy object.

### Identity, scope and lifecycle

- `SandboxPolicyNodeStatus.spec.policyRef` requires policy kind, name and UID;
  `nodeRef` requires node name and UID. The entire spec is immutable. A report
  cannot be retargeted to a different policy, node, or recreated object.
- For `SandboxPolicy`, create the report in the **policy's namespace**. Its
  policy reference has no namespace field and resolves only there. For
  `ClusterSandboxPolicy`, create reports in the configured **agent namespace**.
  Use a single configured namespace consistently for cluster-policy reports.
- Writers use `NodeStatusName(policyUID, nodeUID)` as the resource name. This
  hashes a length-prefixed identity into a fixed DNS-safe name. Each node writes
  only its own report's status; it does not contend on the parent policy object.
  Spec immutability does not enforce uniqueness across separately named objects;
  writers must use the canonical name, and readers must reject noncanonical names.
- Set a policy `ownerReference` with the same kind/name/UID as `policyRef`.
  Namespaced dependents can reference a same-namespace policy or a cluster policy,
  consistent with [Kubernetes ownership rules](https://kubernetes.io/docs/concepts/architecture/garbage-collection/).
  Do not add a second Node owner: either surviving owner would retain the report.
  A future controller must remove reports for deleted/recreated nodes and ignore
  old node/policy UIDs. Normal policy deletion can garbage-collect owned reports;
  orphan deletion requires explicit controller cleanup.
- These are still normal CRDs, stored by Kubernetes in etcd, not SQLite/files.
  Neither admission nor these API types resolve referenced objects or authenticate
  the reporting node. Runtime identity validation and least-privilege writer RBAC
  remain prerequisites for trustworthy enforcement status, outside this slice.
  Keep report create/update and status permissions separate from tenant policy
  authoring permissions: a tenant able to forge reports can spoof readiness.
  Moving all reports to an agent namespace is not an RBAC-only change: namespaced
  policy references and same-namespace owner/garbage-collection semantics would
  need a separately designed API migration.

### Gateway state per policy and node

For a policy with an `http` section, the node agent adds an `http` block to
its report:

| Field | Meaning |
|---|---|
| `boundPods` | Number of selected pods on the node whose AI traffic goes through the gateway. |
| `preAttachBypass` | Count of bound pods that still have connections opened before the bind, which bypass the gateway. A kernel older than 6.5 cannot close them. |
| `needRestart` | Pods that must restart before they can be bound, each as `<namespace>/<pod>`. A report of a `ClusterSandboxPolicy` covers pods of many namespaces, so a bare pod name would collide. At most 64 entries, no duplicates. A writer that drops entries sets `truncated`; the dropped count is not recorded. |
| `gate` | Effect of the node's health gate on these pods: `redirecting`, `failing_open`, `failing_closed` or `not_bound`. |
| `nodeControllerDegraded` | The node controller's certificate health probe failed, so the node-agent keeps the last value it read. A failed Envoy or processor probe opens the gate instead and shows in `gate`. |
| `bypass` | The bound pods with a `sandbox.kubescape.io/gateway-bypass` annotation, so an owner can see the annotation is applied. One entry per pod, sorted by `namespace` and `pod`, at most 64. Each has `entries` (valid annotation entries), `invalid` (rejected ones), `names` (name and wildcard entries), `namesResolved` (names with at least one live address, at most `names`), `destinations` (addresses written to the node's bypass map), `destinationsDropped` (addresses not written: past the per-pod cap or a failed write), `forgedAnswers` (DNS answers seen leaving the pod with its nameserver's address) and, when names are not resolved, `namesOff` with the reason (at most 128 characters). `namespace` and `pod` are DNS names. |
| `bypassDropped` | Pods with the annotation that `bypass` leaves out. Independent of `truncated`: dropping pods here does not set it, so a change in the list alone never forces a status write. |
| `failOpenWindows` | The node's latest health-gate windows, oldest first, at most 8 (`MaxStatusFailOpenWindows`, also the CRD schema's `maxItems`). Each has `openedAt` (when an `allow` binding first failed open in the window, not when the gate left `redirecting`; after a lease lapse or a node-agent restart, when node-agent found the window, so pods may have gone direct before it) and `closedAt` (the gate redirects again, after the recovery's socket kills; a pod whose kill could not run is counted in `preAttachBypass`). The window still open has no `closedAt`. A reader keeps each window it has not seen, so a window that opens and closes between two up-syncs is not lost. No rule ties `closedAt` to `openedAt`, so a clock step cannot make the API server refuse the report. |

All fields except `needRestart`, `bypass`, `bypassDropped` and
`failOpenWindows` are required when the block is present, so a zero count or
`false` is written out. A report without the block stays valid. `bypass`,
`bypassDropped` and `failOpenWindows` are optional and omitted when empty or
zero, so a writer from before them stays valid; a cluster with the older
definition prunes them.

### Bounded snapshots and honest truncation

Per report, schema limits are 64 entries **per** rule-detail collection
(`degraded`, `appliesOnRestart`, `shadowedAllows`, `ruleHitCounts`), 8 conditions,
256-character rule names, 128-character condition type/reason codes,
512-character diagnostic messages/degradation reasons, and 2048-character errors.
These bound status detail size, **not** policy rule count or cluster node count.
Regression tests populate every detail limit with JSON-escaped control characters
and verify the snapshot stays below 768 KiB. Keep report metadata minimal; the
usual Kubernetes whole-object request/storage limits still apply.

Future writers must emit full collection cardinalities in `status.counts`, retain
a deterministic first 64 details in rule-name order, and set `truncated: true`
when entries or diagnostic text are omitted. Admission rejects counts smaller
than stored details and omitted counted entries with `truncated: false`.
Condition lists must remain within their documented 8-entry contract; readers
must not infer Ready from missing or omitted conditions. Diagnostic text may be
shortened at Unicode-character boundaries with the truncation flag set; stable
rule identifiers and condition codes must never be silently shortened. Full
per-rule telemetry belongs in the event/metrics pipeline, not this snapshot.
The report is replaced, not append-only, so it does not grow over time.

A future **single aggregation controller** writes policy summaries, not each node.
`total` counts eligible nodes; `reporting` counts canonical, fresh reports for live
policy/node UIDs and the policy's current generation. Per-node `observedGeneration`
refers to the **parent policy generation**, not the report object's generation,
and records the latest processed attempt, including a failed compile. `stale` is
true when the node still enforces an older generation (for example after a failed
compile) or cannot confirm protection; `compiled`/`lastCompiled` then retain
last-good information. A failure that leaves the current generation enforced on
the installed bindings sets Ready=False but not `stale`.
`appliedGeneration` is the parent policy generation the node enforces now: it
lags `observedGeneration` while a rejected revision leaves last-good bindings in
place, is the oldest generation when bindings differ, and is absent when the node
enforces no revision. Admission rejects an `appliedGeneration` above
`observedGeneration`. `tier: none` means the node can neither enforce nor audit the
policy (for example, BPF LSM is not active on the host). The
required `lastReported` heartbeat timestamps the snapshot independently of
`lastCompiled`; reports past the configured freshness deadline are not current. Nodes without a current report are
not Ready. `ready` counts explicit `Ready=True`, non-stale reports; `degraded`
and `stale` are independent categories and may overlap. Read degradation from the
full counts, not the truncated list. Every categorized count must be at most
`reporting`, which must be at most `total`; Ready and stale are disjoint
(`ready <= reporting - stale`). Restart and shadowed-rule detail lists are sets,
so duplicate names cannot consume bounded slots or inflate cardinalities. Match `observedGeneration` and check
`lastAggregated` freshness before trusting the summary. A generation change,
removed node or missing report must never leave an old Ready count treated as
current. Aggregation, cleanup, freshness expiry and status writes are deliberately
not implemented by this API-only PR.

## Gateway node status

`SandboxGatewayNodeStatus` holds what is true of a node, not of a policy: the
state of the sandbox gateway that runs there. It is cluster-scoped, there is one
object per node, and `metadata.name` is the node name. It has no `spec`.

```yaml
status:
  envoy: {up: true, version: "1.40.2"}
  processor: {up: true, evaluator: available}   # available | unavailable
  nodeController: {up: true}
  overloaded: false
  names: {cached: 15, minted: 42, cap: 10000}
  mintRateLimited: 0
  refusedOverCap: 0
  degradedDecisions: 0
  decryptValidUntil: "2026-11-22T10:12:03Z"
  observedAt: "2026-11-22T09:12:03Z"
  failures:
  - {namespace: agents, pod: agent-7c9f, host: api.example.com, kind: handshake_failed, count: 12, firstSeen: "2026-11-22T08:40:00Z", lastSeen: "2026-11-22T09:11:58Z"}
  failuresDropped: 0
```

- The object has one writer, the gateway's node controller. It creates the
  object with no status, then writes `status` through the status subresource.
  A create request cannot set status, so an object with only metadata is valid.
- Once `status` is present, every field is required except `envoy.version`
  and `decryptValidUntil`. `false` and `0` are written out.
- `processor.evaluator: unavailable` means the processor has no rule evaluator
  and passes every request.
- `names.cached` is the number of names the node holds a certificate for now,
  and `names.cap` the limit the node controller applies to it; `names.minted` counts every certificate minted since
  the node controller started. `mintRateLimited` counts names the global mint
  rate limit held back, and `refusedOverCap` names refused at the cap.
- Nothing deletes these objects once a node is gone, and the role that writes
  them cannot. The writer sets an `ownerReference` to the `Node` when it creates
  the object (without `blockOwnerDeletion`), so garbage collection removes the
  object with its node. Readers must not treat the existence of an object as
  proof that the gateway is installed or healthy: check `observedAt` against a
  freshness bound of their own, and `decryptValidUntil` before relying on
  decryption.
- Counts cannot be negative.
- `failures` lists TLS and protocol failures per pod and host, at most 64
  entries. Each has the pod's `namespace` and `pod`, the `host` (the server
  name, or the destination `ip:port` when the client sent none), a `kind`, a
  `count` of at least 1, and `firstSeen`/`lastSeen`. The kinds are
  `handshake_failed` (the client's TLS handshake with the gateway failed, for
  example a client that pins its own CA), `closed_without_request` (the client
  closed a TLS connection before sending anything over it), `not_http_over_tls`
  (the decrypted bytes are not HTTP), `upstream_tls_failed` (the TLS connection
  to the destination failed, for example one that wants a client certificate)
  and `refused_name` (a name the gateway never gets a certificate for). The
  schema accepts any lowercase kind, so a newer writer can add one: readers
  must skip kinds they do not know. `failuresDropped` counts failures the list
  leaves out since the writer started. Both fields are optional, so a writer
  from before them stays valid; a cluster with the older definition prunes
  them.
- The schema cannot check that the name is a real node, or that a writer only
  touches its own node's object. RBAC decides who may write the kind at all.

Per-policy facts (bound pods, the gate's effect) stay in
`SandboxPolicyNodeStatus`, under `status.http`.

## Generation and validation

From the storage repository:

```sh
hack/update-sandbox-codegen.sh
# Also synchronize the installation chart, when working in both repositories:
hack/update-sandbox-codegen.sh --chart-crds-dir /tmp/sandbox-crds
go test ./pkg/apis/sandbox/... ./hack/sandbox-crds
hack/verify-sandbox-crds.sh -count=1
```

`artifacts/sandboxpolicy/*.crd.yaml` are canonical generated manifests. The chart
copies live under `charts/kubescape-operator/templates/sandbox-policy-crds/` in
`kubescape/helm-charts`. Each chart file keeps its own Helm metadata header and
takes only `spec` from the generated manifest, so generate into a scratch
directory and copy the `spec` blocks across.
`hack/update-sandbox-codegen.sh` needs the `vendor/` tree; run `go mod vendor` first.
Six `*.example.yaml` files exercise the API, one per kind plus a `SandboxPolicy`
with an `http` section; they are not installed by the chart.
The general `hack/verify-codegen.sh` compares generated manifests in temporary
output against committed artifacts without modifying them; regression tests
cover clean, stale, missing, obsolete and failed-generation cases.
The regular tests pin manifest/type coverage, examples, scheme registration,
JSON round trips, explicit-false predicates, deep copies and semantic validation.

The verification script runs the Kubernetes definition, structural, OpenAPI,
pruning and CEL validators without contacting a cluster. It uses an isolated
copy of the existing go.mod/go.sum with `-mod=mod`: the test-only validation
packages are in an existing dependency but not production's vendor tree. No new
dependencies, version changes or vendor updates are required. Existing YAML and
apiextensions dependencies are now classified as direct imports. Network access may be
needed if those existing modules are not cached.

Runtime consumption, compiler, eBPF/seccomp, telemetry, backend intents,
ownership admission, RBAC changes and cluster deployment are deliberately
outside this API-only slice. Installing the CRDs alone provides **no enforcement**.
