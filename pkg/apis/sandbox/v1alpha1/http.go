package v1alpha1

import (
	"fmt"
	"regexp"
	"unicode/utf8"
)

// HTTPDefaultAction is the verdict for a request that no http rule decides.
// Audit lets the request through and records it.
type HTTPDefaultAction string

const (
	HTTPDefaultAllow HTTPDefaultAction = "allow"
	HTTPDefaultDeny  HTTPDefaultAction = "deny"
	HTTPDefaultAudit HTTPDefaultAction = "audit"
)

// HTTPUnavailable is the fail posture: what happens to covered traffic while
// the gateway cannot decide. Omission means allow; the API server sets no default.
type HTTPUnavailable string

const (
	HTTPUnavailableAllow HTTPUnavailable = "allow"
	HTTPUnavailableDeny  HTTPUnavailable = "deny"
)

// HTTPSection holds the rules a gateway evaluates on HTTP requests. A deny
// outside its own except list wins, then an allow, then the default; an allow
// never cancels a deny. Rule names are unique across every section of a policy,
// this one included, so a compiler that derives an http rule from the same policy
// rule as a kernel rule gives it a distinct name (for example an "http-" part).
type HTTPSection struct {
	Default HTTPDefault `json:"default"`
	// DefaultMode gives each default its own mode; an omitted class runs at
	// PolicySpec.Mode, and policy off still wins.
	DefaultMode   *HTTPDefaultModes `json:"defaultMode,omitempty"`
	OnUnavailable HTTPUnavailable   `json:"onUnavailable,omitempty"`
	Rules         []HTTPRule        `json:"rules,omitempty"`
}

// HTTPDefault is complete: every traffic class requires a value.
type HTTPDefault struct {
	LLM   HTTPDefaultAction `json:"llm"`
	MCP   HTTPDefaultAction `json:"mcp"`
	Other HTTPDefaultAction `json:"other"`
}

// HTTPDefaultModes permits independently omitted classes.
type HTTPDefaultModes struct {
	LLM   RuleMode `json:"llm,omitempty"`
	MCP   RuleMode `json:"mcp,omitempty"`
	Other RuleMode `json:"other,omitempty"`
}

// Traffic classes of the http defaults.
const (
	HTTPClassLLM   = "llm"
	HTTPClassMCP   = "mcp"
	HTTPClassOther = "other"
)

// For is the default of a traffic class; other for any class it does not name.
func (d HTTPDefault) For(class string) HTTPDefaultAction {
	switch class {
	case HTTPClassLLM:
		return d.LLM
	case HTTPClassMCP:
		return d.MCP
	}
	return d.Other
}

// For is the own mode of a traffic class, as HTTPDefault.For; "" when unset or m is nil.
func (m *HTTPDefaultModes) For(class string) RuleMode {
	if m == nil {
		return ""
	}
	return RuleMode(HTTPDefault{LLM: HTTPDefaultAction(m.LLM), MCP: HTTPDefaultAction(m.MCP), Other: HTTPDefaultAction(m.Other)}.For(class))
}

// HTTPRule has no actor: the gateway sees requests, not processes. Mode
// inherits PolicySpec.Mode when omitted; policy off still wins. The target must
// name at least one predicate: a rule that matches every request is written
// with one, for example destClass.
type HTTPRule struct {
	// Name is unique across every section in a policy.
	Name   string          `json:"name"`
	Target HTTPTarget      `json:"target"`
	Action Action          `json:"action"`
	Except []HTTPException `json:"except,omitempty"`
	Mode   RuleMode        `json:"mode,omitempty"`
	// Origin is optional; a present empty label is distinct from omission.
	Origin *string `json:"origin,omitempty"`
}

// HTTPTarget predicates are ANDed; entries within each list are ORed.
type HTTPTarget struct {
	DestClass []string       `json:"destClass,omitempty"`
	Host      []string       `json:"host,omitempty"`
	LLM       *HTTPLLMTarget `json:"llm,omitempty"`
	MCP       *HTTPMCPTarget `json:"mcp,omitempty"`
	// Method entries are uppercase HTTP methods.
	Method []string `json:"method,omitempty"`
	// Path entries start with "/"; a trailing "/*" matches one or more
	// segments, any other '*' matches within one segment.
	Path    []string           `json:"path,omitempty"`
	Headers []HTTPHeaderTarget `json:"headers,omitempty"`
}

// HTTPHeaderTarget matches a request header by name, case-insensitively, and
// value patterns, where '*' matches any run: ["*"] matches any value. Value is
// required, so pruning a misspelled key cannot leave a name-only entry.
type HTTPHeaderTarget struct {
	Name  string   `json:"name"`
	Value []string `json:"value"`
}

// Patterns the admission schema enforces too.
const (
	HTTPMethodPattern     = `^[A-Z]+(-[A-Z]+)*$`
	HTTPPathPattern       = `^/[^?#%\\\x00-\x1f\x7f]*$`
	HTTPHeaderNamePattern = "^[!#$%&'*+.^_`|~0-9A-Za-z-]+$"
)

var (
	httpMethodRE     = regexp.MustCompile(HTTPMethodPattern)
	httpPathRE       = regexp.MustCompile(HTTPPathPattern)
	httpHeaderNameRE = regexp.MustCompile(HTTPHeaderNamePattern)
)

// HTTPLLMTarget matches a request to a model provider. Model applies only to
// requests that carry a model.
type HTTPLLMTarget struct {
	Provider []string `json:"provider,omitempty"`
	Region   []string `json:"region,omitempty"`
	Account  []string `json:"account,omitempty"`
	Model    []string `json:"model,omitempty"`
}

// HTTPMCPTarget matches an MCP request: a JSON-RPC message over streamable
// HTTP. Server matches the host the request is sent to and method the JSON-RPC
// method. In a batch, a deny matches when any call does, an allow or exception
// only when every call does.
type HTTPMCPTarget struct {
	Server []string `json:"server,omitempty"`
	Method []string `json:"method,omitempty"`
}

// HTTPException lifts only its containing deny and needs at least one target
// predicate: an empty exception would lift the whole deny.
type HTTPException struct {
	Target *HTTPTarget `json:"target,omitempty"`
}

func (t *HTTPTarget) hasPredicate() bool {
	if t == nil {
		return false
	}
	llm := t.LLM != nil && (len(t.LLM.Provider) > 0 || len(t.LLM.Region) > 0 || len(t.LLM.Account) > 0 || len(t.LLM.Model) > 0)
	mcp := t.MCP != nil && (len(t.MCP.Server) > 0 || len(t.MCP.Method) > 0)
	return len(t.DestClass) > 0 || len(t.Host) > 0 || llm || mcp || len(t.Method) > 0 || len(t.Path) > 0 || len(t.Headers) > 0
}

func (e HTTPException) Validate() error {
	if !e.Target.hasPredicate() {
		return fmt.Errorf("exception requires at least one target predicate")
	}
	return e.Target.validateEntries()
}

func noEmpty(label string, entries []string) error {
	for _, entry := range entries {
		if entry == "" {
			return fmt.Errorf("%s entries must not be empty", label)
		}
	}
	return nil
}

// validateEntries rejects empty strings, which the admission schema rejects too.
func (t *HTTPTarget) validateEntries() error {
	for _, list := range []struct {
		label   string
		entries []string
	}{{"target destClass", t.DestClass}, {"target host", t.Host}} {
		if err := noEmpty(list.label, list.entries); err != nil {
			return err
		}
	}
	type list struct {
		label   string
		entries []string
	}
	var lists []list
	if t.LLM != nil {
		lists = append(lists, list{"llm provider", t.LLM.Provider}, list{"llm region", t.LLM.Region}, list{"llm account", t.LLM.Account}, list{"llm model", t.LLM.Model})
	}
	if t.MCP != nil {
		lists = append(lists, list{"mcp server", t.MCP.Server}, list{"mcp method", t.MCP.Method})
	}
	lists = append(lists, list{"target method", t.Method}, list{"target path", t.Path})
	for _, h := range t.Headers {
		lists = append(lists, list{"header value", h.Value})
	}
	for _, l := range lists {
		if err := noEmpty(l.label, l.entries); err != nil {
			return err
		}
	}
	for _, m := range t.Method {
		if !httpMethodRE.MatchString(m) {
			return fmt.Errorf("target method %q must be an uppercase HTTP method", m)
		}
	}
	for _, p := range t.Path {
		if !httpPathRE.MatchString(p) {
			return fmt.Errorf("target path %q must start with / and hold no ?, #, %%, \\ or control characters", p)
		}
	}
	for _, h := range t.Headers {
		if !httpHeaderNameRE.MatchString(h.Name) {
			return fmt.Errorf("header name %q must be an HTTP header name", h.Name)
		}
		if len(h.Value) == 0 {
			return fmt.Errorf("header %q requires a value list; use [\"*\"] to match any value", h.Name)
		}
	}
	return nil
}

func validHTTPDefault(a HTTPDefaultAction) bool {
	return a == HTTPDefaultAllow || a == HTTPDefaultDeny || a == HTTPDefaultAudit
}

// Validate checks the semantic constraints of the section. Like
// ValidatePolicySpec it complements the admission schema.
func (s HTTPSection) Validate() error {
	for _, d := range []struct {
		key   string
		value HTTPDefaultAction
	}{{"llm", s.Default.LLM}, {"mcp", s.Default.MCP}, {"other", s.Default.Other}} {
		if !validHTTPDefault(d.value) {
			return fmt.Errorf("http: default.%s must be allow, deny or audit", d.key)
		}
	}
	if m := s.DefaultMode; m != nil {
		if err := validateDefaultModes(m.LLM, m.MCP, m.Other); err != nil {
			return fmt.Errorf("http: %w", err)
		}
	}
	if s.OnUnavailable != "" && s.OnUnavailable != HTTPUnavailableAllow && s.OnUnavailable != HTTPUnavailableDeny {
		return fmt.Errorf("http: onUnavailable must be allow or deny when specified")
	}
	names := map[string]bool{}
	for _, rule := range s.Rules {
		if rule.Name == "" {
			return fmt.Errorf("http: rule name must not be empty")
		}
		if utf8.RuneCountInString(rule.Name) > MaxRuleNameLength {
			return fmt.Errorf("http: rule name must be at most %d characters", MaxRuleNameLength)
		}
		if names[rule.Name] {
			return fmt.Errorf("http: rule name %q must be unique in the http section", rule.Name)
		}
		names[rule.Name] = true
		if rule.Action != ActionAllow && rule.Action != ActionDeny {
			return fmt.Errorf("http: rule %q: action must be allow or deny", rule.Name)
		}
		if rule.Mode != "" && rule.Mode != RuleAudit && rule.Mode != RuleEnforce {
			return fmt.Errorf("http: rule %q: mode must be audit or enforce when specified", rule.Name)
		}
		// Pruning turns a target made only of unsupported keys into {}, which
		// would match every request; an allow like that beats default.llm: deny.
		if !rule.Target.hasPredicate() {
			return fmt.Errorf("http: rule %q: rule target requires at least one predicate", rule.Name)
		}
		if err := rule.Target.validateEntries(); err != nil {
			return fmt.Errorf("http: rule %q: %w", rule.Name, err)
		}
		if err := validateExceptions(Rule{Name: rule.Name, Action: rule.Action}, rule.Except); err != nil {
			return fmt.Errorf("http: %w", err)
		}
	}
	return nil
}
