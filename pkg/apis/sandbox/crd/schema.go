// Package crd provides the canonical SandboxPolicy CRD definitions. Keeping
// construction here lets manifests and API tests share one reproducible schema.
package crd

import (
	"encoding/json"
	"fmt"
	"sort"

	sandbox "github.com/kubescape/storage/pkg/apis/sandbox/v1alpha1"
	apiextensions "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

type schema = apiextensions.JSONSchemaProps

func object(properties map[string]schema, required ...string) schema {
	return schema{Type: "object", Properties: properties, Required: required}
}
func text() schema { return schema{Type: "string", MinLength: int64ptr(1)} }
func enumeration(values ...string) schema {
	s := text()
	for _, value := range values {
		b, _ := json.Marshal(value)
		s.Enum = append(s.Enum, apiextensions.JSON{Raw: b})
	}
	return s
}
func array(item schema) schema {
	return schema{Type: "array", Items: &apiextensions.JSONSchemaPropsOrArray{Schema: &item}, MinItems: int64ptr(1)}
}
func listMap(item schema, keys ...string) schema {
	s := array(item)
	s.MinItems = nil
	s.XListType = stringptr("map")
	s.XListMapKeys = keys
	return s
}
func stringList() schema          { return array(text()) }
func patterned(p string) schema   { s := text(); s.Pattern = p; return s }
func nonnegative() schema         { return schema{Type: "integer", Format: "int64", Minimum: floatptr(0)} }
func boolean() schema             { return schema{Type: "boolean"} }
func int64ptr(v int64) *int64     { return &v }
func floatptr(v float64) *float64 { return &v }
func stringptr(v string) *string  { return &v }
func mapOf(value schema) schema {
	return schema{Type: "object", AdditionalProperties: &apiextensions.JSONSchemaPropsOrBool{Allows: true, Schema: &value}}
}
func action() schema   { return enumeration("allow", "deny") }
func ruleMode() schema { return enumeration("audit", "enforce") }
func pathFields() map[string]schema {
	return map[string]schema{"path": stringList(), "pathClass": stringList(), "fromImage": boolean(), "fsType": array(enumeration("tmpfs", "overlay", "memfd", "deleted", "procfs", "sysfs"))}
}
func actor() schema {
	uid := nonnegative()
	uid.Maximum = floatptr(4294967295)
	depth := nonnegative()
	depth.Minimum = floatptr(1)
	depth.Maximum = floatptr(sandbox.MaxAncestorDepth)
	depth.Format = "int32"
	return object(map[string]schema{
		"path": stringList(), "fromImage": boolean(), "role": stringList(), "uid": array(uid), "container": stringList(),
		"ancestor": object(map[string]schema{"path": stringList(), "depth": depth}, "path", "depth"),
	})
}
func labelSelector() schema {
	values := array(schema{Type: "string"})
	values.MinItems = nil
	expression := object(map[string]schema{"key": text(), "operator": enumeration("In", "NotIn", "Exists", "DoesNotExist"), "values": values}, "key", "operator")
	expression.XValidations = apiextensions.ValidationRules{{Rule: "self.operator in ['In', 'NotIn'] ? has(self.values) && size(self.values) > 0 : !has(self.values) || size(self.values) == 0", Message: "In/NotIn require values; Exists/DoesNotExist forbid values"}}
	labels := mapOf(schema{Type: "string"})
	expressions := array(expression)
	expressions.MinItems = nil
	selector := object(map[string]schema{"matchLabels": labels, "matchExpressions": expressions})
	// metav1.LabelSelector is an atomic struct. Preserve that native apply
	// contract so multiple managers cannot assemble an unintended selector.
	selector.XMapType = stringptr("atomic")
	return selector
}
func classes() schema {
	entries := stringList()
	entries.MinItems = nil
	named := mapOf(entries)
	named.XValidations = apiextensions.ValidationRules{{Rule: "self.all(k, size(k) > 0)", Message: "class names must not be empty"}}
	return object(map[string]schema{"pathClasses": named, "destClasses": named})
}

// predicatePresence is a structural validation branch, not a second schema.
// Nonempty list constraints live in the structural fields; explicit false is
// a predicate. An empty nested argv object is not a predicate.
func predicatePresence(s schema) schema {
	keys := make([]string, 0, len(s.Properties))
	for key, prop := range s.Properties {
		if prop.Not == nil {
			keys = append(keys, key)
		}
	}
	sort.Strings(keys)
	result := schema{}
	for _, key := range keys {
		branch := schema{Required: []string{key}}
		if key == "argv" || key == "llm" || key == "mcp" {
			branch.Properties = map[string]schema{key: predicatePresence(s.Properties[key])}
		}
		result.AnyOf = append(result.AnyOf, branch)
	}
	return result
}
func rule(target schema) schema {
	exceptionTarget := *target.DeepCopy()
	if role, ok := exceptionTarget.Properties["setRole"]; ok {
		// Preserve the known effect through pruning so an invalid exception cannot
		// silently become a broader actor-only exception.
		exceptionTarget.Properties["setRole"] = forbidden(role)
	}
	actorSchema := actor()
	exception := object(map[string]schema{"actor": actorSchema, "target": exceptionTarget})
	exception.AnyOf = []schema{
		{Required: []string{"actor"}, Properties: map[string]schema{"actor": predicatePresence(actorSchema)}},
		{Required: []string{"target"}, Properties: map[string]schema{"target": predicatePresence(exceptionTarget)}},
	}
	exceptions := array(exception)
	exceptions.MinItems = nil
	result := object(map[string]schema{
		"name": boundedText(sandbox.MaxRuleNameLength), "description": {Type: "string"}, "actor": actorSchema, "target": target,
		"action": action(), "mode": ruleMode(), "origin": {Type: "string"}, "except": exceptions,
	}, "name", "target", "action")
	// Structural presence checks avoid CEL cost amplification through unbounded
	// rule and exception lists. Even an explicitly empty except is deny-only.
	result.AnyOf = []schema{
		{Properties: map[string]schema{"action": {Enum: []apiextensions.JSON{{Raw: []byte(`"deny"`)}}}}},
		{Not: &schema{Required: []string{"except"}}},
	}
	return result
}
func section(defaultSchema, target schema) schema {
	return object(map[string]schema{"default": defaultSchema, "defaultMode": ruleMode(), "defaultOrigin": {Type: "string"}, "rules": listMap(rule(target), "name")}, "default")
}
func accessMetadata(value schema) schema {
	fields := map[string]schema{}
	for _, key := range []string{"read", "write", "create", "delete", "rename", "chmod", "execMap"} {
		fields[key] = value
	}
	return object(fields)
}
func execSection() schema {
	fields := pathFields()
	fields["argv"] = object(map[string]schema{"contains": stringList(), "prefix": stringList(), "stdinIsPipe": boolean()})
	fields["setRole"] = text()
	return section(action(), object(fields))
}
func fileSection() schema {
	fields := pathFields()
	fields["access"] = array(enumeration("read", "write", "create", "delete", "rename", "chmod", "execMap"))
	defaults := object(map[string]schema{"read": action(), "write": action(), "create": action(), "delete": action(), "rename": action(), "chmod": action(), "execMap": action()}, "read", "write", "create", "delete", "rename", "chmod", "execMap")
	result := object(map[string]schema{"default": action(), "defaultByAccess": defaults,
		"defaultMode": ruleMode(), "defaultOrigin": {Type: "string"},
		"defaultModeByAccess": accessMetadata(ruleMode()), "defaultOriginByAccess": accessMetadata(schema{Type: "string"}),
		"rules": listMap(rule(object(fields)), "name")})
	result.XValidations = apiextensions.ValidationRules{
		{Rule: "has(self.default) != has(self.defaultByAccess)", Message: "exactly one of default and defaultByAccess is required"},
		{Rule: "has(self.default) || (!has(self.defaultMode) && !has(self.defaultOrigin))", Message: "scalar metadata requires scalar default"},
		{Rule: "has(self.defaultByAccess) || (!has(self.defaultModeByAccess) && !has(self.defaultOriginByAccess))", Message: "per-access metadata requires defaultByAccess"},
	}
	return result
}
func networkSection() schema {
	port := schema{
		XIntOrString: true,
		AnyOf:        []schema{{Type: "integer"}, {Type: "string"}},
		Minimum:      floatptr(1), Maximum: floatptr(65535),
		MaxLength: int64ptr(11), Pattern: `^[0-9]{1,5}-[0-9]{1,5}$`,
	}
	// Ordered string-range endpoints are checked by ValidatePolicySpec. CEL
	// here would require arbitrary limits on enclosing rule/port lists merely
	// to satisfy admission cost estimates; the design defines no such limits.

	cidr := text()
	cidr.Format = "cidr"
	target := object(map[string]schema{
		"cidr": array(cidr), "ports": array(port), "proto": array(enumeration("tcp", "udp", "icmp", "unix")),
		"dnsName": stringList(), "destClass": stringList(), "direction": enumeration("egress", "listen"),
	})
	// CIDR format provides baseline admission on Kubernetes 1.28; consumers use
	// netip for strict syntax (the format allows leading zeros). DNS/globs remain
	// consumer checks.
	result := section(object(map[string]schema{"egress": action(), "listen": action()}, "egress", "listen"), target)
	result.Properties["defaultMode"] = object(map[string]schema{"egress": ruleMode(), "listen": ruleMode()})
	result.Properties["defaultOrigin"] = object(map[string]schema{"egress": {Type: "string"}, "listen": {Type: "string"}})
	return result
}

// forbidden retains known removed predicates through pruning so admission rejects
// them, rather than silently broadening a rule by deleting its constraint.
func forbidden(s schema) schema { s.Not = &schema{}; return s }
func privilegeSection() schema {
	fields := map[string]schema{
		"pathClass": stringList(),
		"path":      forbidden(stringList()), "fromImage": forbidden(boolean()), "fsType": forbidden(stringList()),
		"syscall":    array(enumeration("unshare", "setns", "clone", "clone3", "mount", "umount2", "pivot_root", "chroot", "open_tree", "move_mount", "ptrace", "process_vm_readv", "process_vm_writev", "init_module", "finit_module", "bpf", "perf_event_open", "kexec_load", "keyctl", "userfaultfd", "io_uring_setup", "mknod", "setuid", "setgid", "capset")),
		"flags":      array(enumeration("CLONE_NEWUSER", "CLONE_NEWNS", "CLONE_NEWPID", "CLONE_NEWNET", "CLONE_NEWUTS", "CLONE_NEWIPC", "CLONE_NEWCGROUP")),
		"capability": stringList(), "mountFsType": stringList(),
	}
	target := object(fields)
	// Presence-only oneOf avoids CEL cost amplification across unbounded rule lists
	// on Kubernetes 1.28 while preserving the single-primitive contract.
	target.OneOf = []schema{{Required: []string{"syscall"}}, {Required: []string{"capability"}}, {Required: []string{"mountFsType"}}, {Required: []string{"pathClass"}}}
	target.AnyOf = []schema{{Not: &schema{Required: []string{"flags"}}}, {Required: []string{"syscall"}}}
	return section(action(), target)
}
func identitySection() schema {
	fields := map[string]schema{"path": stringList(), "pathClass": stringList(), "imds": boolean(), "envRead": boolean(), "fromImage": forbidden(boolean()), "fsType": forbidden(stringList())}
	target := object(fields)
	target.OneOf = []schema{
		{AnyOf: []schema{{Required: []string{"path"}}, {Required: []string{"pathClass"}}}},
		{Required: []string{"imds"}}, {Required: []string{"envRead"}},
	}
	return section(action(), target)
}

// httpSection has no defaults: read-back compares what was sent with what is
// stored. An actor is kept as a forbidden property so admission rejects it;
// pruning it would silently widen the rule.
func httpSection() schema {
	llm := object(map[string]schema{"provider": stringList(), "region": stringList(), "account": stringList(), "model": stringList()})
	mcp := object(map[string]schema{"server": stringList(), "method": stringList()})
	// value is required: pruning drops a misspelled key, and a header entry left with only its name would match any value.
	header := object(map[string]schema{"name": patterned(sandbox.HTTPHeaderNamePattern), "value": stringList()}, "name", "value")
	target := object(map[string]schema{
		"destClass": stringList(), "host": stringList(), "llm": llm, "mcp": mcp,
		"method": array(patterned(sandbox.HTTPMethodPattern)), "path": array(patterned(sandbox.HTTPPathPattern)), "headers": array(header),
	})
	exceptionTarget := *target.DeepCopy()
	exceptionTarget.AnyOf = predicatePresence(exceptionTarget).AnyOf
	exception := object(map[string]schema{"target": exceptionTarget, "actor": forbidden(object(nil))}, "target")
	exceptions := array(exception)
	exceptions.MinItems = nil
	// A target must name a predicate. Pruning turns a target made only of
	// unsupported keys into {}, which would match every request.
	ruleTarget := *target.DeepCopy()
	ruleTarget.AnyOf = predicatePresence(ruleTarget).AnyOf
	rule := object(map[string]schema{
		"name": boundedText(sandbox.MaxRuleNameLength), "target": ruleTarget, "action": action(), "mode": ruleMode(),
		"origin": {Type: "string"}, "except": exceptions, "actor": forbidden(object(nil)),
	}, "name", "target", "action")
	// Even an explicitly empty except is deny-only, as in the kernel sections.
	rule.AnyOf = []schema{
		{Properties: map[string]schema{"action": {Enum: []apiextensions.JSON{{Raw: []byte(`"deny"`)}}}}},
		{Not: &schema{Required: []string{"except"}}},
	}
	defaultAction := enumeration("allow", "deny", "audit")
	return object(map[string]schema{
		"default":       object(map[string]schema{"llm": defaultAction, "mcp": defaultAction, "other": defaultAction}, "llm", "mcp", "other"),
		"defaultMode":   object(map[string]schema{"llm": ruleMode(), "mcp": ruleMode(), "other": ruleMode()}),
		"onUnavailable": enumeration("allow", "deny"),
		// The list map makes rule names unique within this section only.
		"rules": listMap(rule, "name"),
	}, "default")
}
func policySpec(cluster bool) schema {
	selectors := map[string]schema{"podSelector": labelSelector()}
	requiredSelectors := []string{"podSelector"}
	if cluster {
		selectors["namespaceSelector"] = labelSelector()
		requiredSelectors = append(requiredSelectors, "namespaceSelector")
	} else {
		// Reject rather than silently prune a misplaced cross-namespace selector.
		// This is a forbidden field, not a supported namespaced API field.
		forbidden := labelSelector()
		forbidden.Not = &schema{}
		forbidden.Description = "Forbidden on SandboxPolicy; use ClusterSandboxPolicy for namespace selection."
		selectors["namespaceSelector"] = forbidden
	}
	source := object(map[string]schema{
		"containerProfile": object(map[string]schema{"name": text()}, "name"),
		"include":          array(enumeration("execs", "opens", "egress", "syscalls", "capabilities")),
	}, "containerProfile", "include")
	return object(map[string]schema{
		"selector": object(selectors, requiredSelectors...), "containers": stringList(), "mode": enumeration("audit", "enforce", "off"),
		"rootRole": text(), "sources": array(source), "classes": classes(),
		"exec": execSection(), "file": fileSection(), "network": networkSection(),
		"privilege": privilegeSection(), "identity": identitySection(), "http": httpSection(),
	}, "selector", "containers", "mode")
}
func boundedText(limit int64) schema {
	s := text()
	s.MaxLength = int64ptr(limit)
	return s
}
func timestamp() schema { return schema{Type: "string", Format: "date-time", MaxLength: int64ptr(64)} }
func conditions() schema {
	s := listMap(object(map[string]schema{
		"type": boundedText(sandbox.MaxStatusConditionKeyLength), "status": enumeration("True", "False", "Unknown"), "observedGeneration": nonnegative(),
		"lastTransitionTime": timestamp(), "reason": boundedText(sandbox.MaxStatusConditionKeyLength),
		"message": {Type: "string", MaxLength: int64ptr(sandbox.MaxStatusDiagnosticLength)},
	}, "type", "status", "lastTransitionTime", "reason", "message"), "type")
	s.MaxItems = int64ptr(sandbox.MaxStatusConditions)
	return s
}
func status() schema {
	summary := object(map[string]schema{"total": nonnegative(), "reporting": nonnegative(), "ready": nonnegative(), "degraded": nonnegative(), "stale": nonnegative()}, "total", "reporting", "ready", "degraded", "stale")
	summary.XValidations = apiextensions.ValidationRules{{Rule: "self.reporting <= self.total && self.ready <= self.reporting && self.degraded <= self.reporting && self.stale <= self.reporting && self.ready <= self.reporting - self.stale", Message: "reporting must be at most total; categories must fit reporting and ready cannot include stale nodes"}}
	return object(map[string]schema{
		"observedGeneration": nonnegative(), "conditions": conditions(), "nodeSummary": summary, "lastAggregated": timestamp(),
	})
}
func nodeStatusSpec() schema {
	spec := object(map[string]schema{
		"policyRef": object(map[string]schema{"kind": enumeration("SandboxPolicy", "ClusterSandboxPolicy"), "name": boundedText(sandbox.MaxReferenceNameLength), "uid": boundedText(sandbox.MaxReferenceUIDLength)}, "kind", "name", "uid"),
		"nodeRef":   object(map[string]schema{"name": boundedText(sandbox.MaxReferenceNameLength), "uid": boundedText(sandbox.MaxReferenceUIDLength)}, "name", "uid"),
	}, "policyRef", "nodeRef")
	spec.XValidations = apiextensions.ValidationRules{{Rule: "self == oldSelf", Message: "policy/node report identity is immutable"}}
	return spec
}
func httpNodeStatus() schema {
	podRef := boundedText(sandbox.MaxPodRefLength)
	podRef.Pattern = fmt.Sprintf(`^[^/]{1,%d}/[^/]{1,%d}$`, sandbox.MaxNamespaceLength, sandbox.MaxPodNameLength)
	pods := array(podRef)
	pods.MinItems = nil
	pods.MaxItems = int64ptr(sandbox.MaxStatusPodNames)
	pods.XListType = stringptr("set")
	return object(map[string]schema{
		"boundPods": nonnegative(), "preAttachBypass": nonnegative(), "needRestart": pods,
		"gate": enumeration("redirecting", "failing_open", "failing_closed", "not_bound"), "nodeControllerDegraded": boolean(),
		"bypass": httpPodBypass(), "bypassDropped": nonnegative(), "failOpenWindows": httpFailOpenWindows(),
	}, "boundPods", "preAttachBypass", "gate", "nodeControllerDegraded")
}

// httpPodBypass is optional so older writers stay valid; one entry per pod. Names are DNS names, so they never escape in JSON.
func httpPodBypass() schema {
	namespace, pod := boundedText(sandbox.MaxNamespaceLength), boundedText(sandbox.MaxPodNameLength)
	namespace.Pattern, pod.Pattern = `^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`, `^[a-z0-9]([-a-z0-9.]*[a-z0-9])?$`
	entry := object(map[string]schema{
		"namespace": namespace, "pod": pod,
		"entries": nonnegative(), "invalid": nonnegative(), "names": nonnegative(), "namesResolved": nonnegative(),
		"destinations": nonnegative(), "destinationsDropped": nonnegative(), "forgedAnswers": nonnegative(),
		"namesOff": {Type: "string", MaxLength: int64ptr(sandbox.MaxBypassNamesOffLength)},
	}, "namespace", "pod", "entries", "invalid", "names", "namesResolved", "destinations", "destinationsDropped", "forgedAnswers")
	entry.XValidations = apiextensions.ValidationRules{{Rule: "self.namesResolved <= self.names", Message: "namesResolved must be at most names"}}
	s := listMap(entry, "namespace", "pod")
	s.MaxItems = int64ptr(sandbox.MaxStatusBypassPods)
	return s
}

// httpFailOpenWindows is optional so older writers stay valid. No rule ties closedAt to openedAt: a clock step must
// not make the API server refuse the whole report.
func httpFailOpenWindows() schema {
	s := array(object(map[string]schema{"openedAt": timestamp(), "closedAt": timestamp()}, "openedAt"))
	s.MinItems = nil
	s.MaxItems = int64ptr(sandbox.MaxStatusFailOpenWindows)
	return s
}
func nodeStatus() schema {
	details := array(boundedText(sandbox.MaxRuleNameLength))
	details.MinItems = nil
	details.MaxItems = int64ptr(sandbox.MaxStatusRuleDetails)
	details.XListType = stringptr("set")
	degraded := listMap(object(map[string]schema{
		"rule": boundedText(sandbox.MaxRuleNameLength), "requested": ruleMode(), "effective": enumeration("audit", "enforce", "tripwire"), "reason": boundedText(sandbox.MaxStatusDiagnosticLength),
	}, "rule", "requested", "effective", "reason"), "rule")
	degraded.MaxItems = int64ptr(sandbox.MaxStatusRuleDetails)
	hits := mapOf(nonnegative())
	hits.MaxProperties = int64ptr(sandbox.MaxStatusRuleDetails)
	hits.XValidations = apiextensions.ValidationRules{{Rule: fmt.Sprintf("self.all(k, size(k) > 0 && size(k) <= %d)", sandbox.MaxRuleNameLength), Message: "rule names must be at most 256 characters"}}
	s := object(map[string]schema{
		"tier":               enumeration("bpf-lsm", "kprobe-override", "tripwire", "seccomp-only", "audit-only", "none"),
		"observedGeneration": nonnegative(), "appliedGeneration": nonnegative(), "lastReported": timestamp(), "conditions": conditions(),
		"compiled": object(map[string]schema{"rules": nonnegative(), "fromSources": nonnegative(), "classesResolved": nonnegative(), "classesUnresolved": nonnegative()}, "rules", "fromSources", "classesResolved", "classesUnresolved"),
		"degraded": degraded, "appliesOnRestart": details, "shadowedAllows": details, "ruleHitCounts": hits,
		"counts":    object(map[string]schema{"degraded": nonnegative(), "appliesOnRestart": nonnegative(), "shadowedAllows": nonnegative(), "ruleHitCounts": nonnegative()}, "degraded", "appliesOnRestart", "shadowedAllows", "ruleHitCounts"),
		"truncated": boolean(), "stale": boolean(), "error": {Type: "string", MaxLength: int64ptr(sandbox.MaxStatusErrorLength)}, "lastCompiled": timestamp(),
		"http": httpNodeStatus(),
	}, "tier", "observedGeneration", "lastReported", "counts", "truncated", "stale")
	s.XValidations = append(s.XValidations, apiextensions.ValidationRule{Rule: "!has(self.appliedGeneration) || self.appliedGeneration <= self.observedGeneration", Message: "appliedGeneration must not exceed observedGeneration"})
	for _, name := range []string{"degraded", "appliesOnRestart", "shadowedAllows", "ruleHitCounts"} {
		size := "(has(self." + name + ") ? size(self." + name + ") : 0)"
		s.XValidations = append(s.XValidations,
			apiextensions.ValidationRule{Rule: "self.counts." + name + " >= " + size, Message: "counts." + name + " must include every stored detail"},
			apiextensions.ValidationRule{Rule: "self.truncated || self.counts." + name + " == " + size, Message: "omitted " + name + " details require truncated=true"},
		)
	}
	return s
}

func gatewayNodeStatus() schema {
	names := object(map[string]schema{"cached": nonnegative(), "minted": nonnegative(), "cap": nonnegative()}, "cached", "minted", "cap")
	return object(map[string]schema{
		"envoy":           object(map[string]schema{"up": boolean(), "version": boundedText(64)}, "up"),
		"processor":       object(map[string]schema{"up": boolean(), "evaluator": enumeration("available", "unavailable")}, "up", "evaluator"),
		"nodeController":  object(map[string]schema{"up": boolean()}, "up"),
		"overloaded":      boolean(),
		"names":           names,
		"mintRateLimited": nonnegative(), "refusedOverCap": nonnegative(), "degradedDecisions": nonnegative(),
		"decryptValidUntil": timestamp(), "observedAt": timestamp(),
		"failures": gatewayFailures(), "failuresDropped": nonnegative(),
	}, "envoy", "processor", "nodeController", "overloaded", "names", "mintRateLimited", "refusedOverCap", "degradedDecisions", "observedAt")
}

// gatewayFailures is optional so older writers stay valid. Kind is open: a newer writer may add kinds.
func gatewayFailures() schema {
	kind := boundedText(64)
	kind.Pattern = `^[a-z][a-z_]*$`
	count := nonnegative()
	count.Minimum = floatptr(1)
	s := array(object(map[string]schema{
		"namespace": boundedText(sandbox.MaxNamespaceLength), "pod": boundedText(sandbox.MaxPodNameLength),
		"host": boundedText(253), "kind": kind, "count": count, "firstSeen": timestamp(), "lastSeen": timestamp(),
	}, "namespace", "pod", "host", "kind", "count", "firstSeen", "lastSeen"))
	s.MinItems = nil
	s.MaxItems = int64ptr(sandbox.MaxGatewayFailures)
	return s
}

// Definitions returns fresh CRDs in a stable order. Policy status uses a
// subresource; classes are configuration and have no agent-written status.
func Definitions() []apiextensions.CustomResourceDefinition {
	var definitions []apiextensions.CustomResourceDefinition
	for _, entry := range []struct {
		kind, plural, singular string
		scope                  apiextensions.ResourceScope
		hasSpec                bool
		spec                   schema
		hasStatus              bool
		statusSchema           schema
	}{
		{"SandboxPolicy", "sandboxpolicies", "sandboxpolicy", apiextensions.NamespaceScoped, true, policySpec(false), true, status()},
		{"ClusterSandboxPolicy", "clustersandboxpolicies", "clustersandboxpolicy", apiextensions.ClusterScoped, true, policySpec(true), true, status()},
		{"SandboxPolicyClasses", "sandboxpolicyclasses", "sandboxpolicyclasses", apiextensions.ClusterScoped, true, classes(), false, schema{}},
		{"SandboxPolicyNodeStatus", "sandboxpolicynodestatuses", "sandboxpolicynodestatus", apiextensions.NamespaceScoped, true, nodeStatusSpec(), true, nodeStatus()},
		// Appended last so the order of the kinds above does not move. It has
		// no spec: everything it holds is written by one agent as status.
		{"SandboxGatewayNodeStatus", "sandboxgatewaynodestatuses", "sandboxgatewaynodestatus", apiextensions.ClusterScoped, false, schema{}, true, gatewayNodeStatus()},
	} {
		props := map[string]schema{"apiVersion": {Type: "string"}, "kind": {Type: "string"}, "metadata": {Type: "object"}}
		var required []string
		if entry.hasSpec {
			props["spec"] = entry.spec
			required = []string{"spec"}
		}
		version := apiextensions.CustomResourceDefinitionVersion{Name: sandbox.SchemeGroupVersion.Version, Served: true, Storage: true}
		if entry.hasStatus {
			props["status"] = entry.statusSchema
			version.Subresources = &apiextensions.CustomResourceSubresources{Status: &apiextensions.CustomResourceSubresourceStatus{}}
		}
		version.Schema = &apiextensions.CustomResourceValidation{OpenAPIV3Schema: ptrSchema(object(props, required...))}
		definitions = append(definitions, apiextensions.CustomResourceDefinition{
			TypeMeta:   metav1.TypeMeta{APIVersion: "apiextensions.k8s.io/v1", Kind: "CustomResourceDefinition"},
			ObjectMeta: metav1.ObjectMeta{Name: entry.plural + "." + sandbox.GroupName},
			Spec:       apiextensions.CustomResourceDefinitionSpec{Group: sandbox.GroupName, Names: apiextensions.CustomResourceDefinitionNames{Kind: entry.kind, ListKind: entry.kind + "List", Plural: entry.plural, Singular: entry.singular}, Scope: entry.scope, Versions: []apiextensions.CustomResourceDefinitionVersion{version}},
		})
	}
	return definitions
}
func ptrSchema(s schema) *schema { return &s }
