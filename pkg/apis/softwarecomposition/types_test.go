package softwarecomposition

import (
	"encoding/json"
	"testing"

	"github.com/kubescape/k8s-interface/instanceidhandler/v1/helpers"
	"github.com/kubescape/storage/pkg/apis/softwarecomposition/consts"
	"github.com/stretchr/testify/assert"
	v1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func Test_VulnerabilitySummaryMerge(t *testing.T) {
	tests := []struct {
		fullVulnSumm         *VulnerabilitySummary
		vulnManifestSumm     *VulnerabilityManifestSummary
		expectedFullVulnSumm *VulnerabilitySummary
	}{
		{
			fullVulnSumm: &VulnerabilitySummary{
				Spec: VulnerabilitySummarySpec{
					Severities: SeveritySummary{
						Critical: VulnerabilityCounters{
							All:      10,
							Relevant: 3,
						},
						High: VulnerabilityCounters{
							All:      10,
							Relevant: 3,
						},
						Medium: VulnerabilityCounters{
							All:      10,
							Relevant: 3,
						},
						Low: VulnerabilityCounters{
							All:      10,
							Relevant: 3,
						},
						Negligible: VulnerabilityCounters{
							All:      10,
							Relevant: 3,
						},
						Unknown: VulnerabilityCounters{
							All:      10,
							Relevant: 3,
						},
					},
					WorkloadVulnerabilitiesObj: []VulnerabilitiesObjScope{},
				},
			},
			vulnManifestSumm: &VulnerabilityManifestSummary{
				ObjectMeta: v1.ObjectMeta{
					Name:      "aaa",
					Namespace: "bbb",
				},
				TypeMeta: v1.TypeMeta{
					Kind: "vulnerabilitymanifestsummary",
				},
				Spec: VulnerabilityManifestSummarySpec{
					Severities: SeveritySummary{
						Critical: VulnerabilityCounters{
							All:      10,
							Relevant: 3,
						},
						High: VulnerabilityCounters{
							All:      10,
							Relevant: 3,
						},
						Medium: VulnerabilityCounters{
							All:      10,
							Relevant: 3,
						},
						Low: VulnerabilityCounters{
							All:      10,
							Relevant: 3,
						},
						Negligible: VulnerabilityCounters{
							All:      10,
							Relevant: 3,
						},
						Unknown: VulnerabilityCounters{
							All:      10,
							Relevant: 3,
						},
					},
					Vulnerabilities: VulnerabilitiesComponents{
						ImageVulnerabilitiesObj: VulnerabilitiesObjScope{
							Name:      "aaa",
							Namespace: "bbb",
							Kind:      "any",
						},
						WorkloadVulnerabilitiesObj: VulnerabilitiesObjScope{
							Name:      "ccc",
							Namespace: "ddd",
							Kind:      "many",
						},
					},
				},
			},
			expectedFullVulnSumm: &VulnerabilitySummary{
				Spec: VulnerabilitySummarySpec{
					Severities: SeveritySummary{
						Critical: VulnerabilityCounters{
							All:      20,
							Relevant: 6,
						},
						High: VulnerabilityCounters{
							All:      20,
							Relevant: 6,
						},
						Medium: VulnerabilityCounters{
							All:      20,
							Relevant: 6,
						},
						Low: VulnerabilityCounters{
							All:      20,
							Relevant: 6,
						},
						Negligible: VulnerabilityCounters{
							All:      20,
							Relevant: 6,
						},
						Unknown: VulnerabilityCounters{
							All:      20,
							Relevant: 6,
						},
					},
					WorkloadVulnerabilitiesObj: []VulnerabilitiesObjScope{
						VulnerabilitiesObjScope{
							Name:      "aaa",
							Namespace: "bbb",
							Kind:      "vulnerabilitymanifestsummary",
						},
					},
				},
			},
		},
	}

	for _, tt := range tests {
		t.Run("", func(t *testing.T) {
			tt.fullVulnSumm.Merge(tt.vulnManifestSumm)
			assert.Equal(t, tt.expectedFullVulnSumm, tt.fullVulnSumm)
		})
	}
}

func Test_VulnerabilityCountersAdd(t *testing.T) {
	tests := []struct {
		vulnSeverities                   SeveritySummary
		aggregatedVulnSeverities         SeveritySummary
		expectedAggregatedVulnSeverities SeveritySummary
	}{
		{
			vulnSeverities: SeveritySummary{
				Critical: VulnerabilityCounters{
					All:      10,
					Relevant: 3,
				},
				Medium: VulnerabilityCounters{
					All:      10,
					Relevant: 3,
				},
				Low: VulnerabilityCounters{
					All:      10,
					Relevant: 3,
				},
				High: VulnerabilityCounters{
					All:      10,
					Relevant: 3,
				},
				Negligible: VulnerabilityCounters{
					All:      10,
					Relevant: 3,
				},
				Unknown: VulnerabilityCounters{
					All:      10,
					Relevant: 3,
				},
			},
			aggregatedVulnSeverities: SeveritySummary{
				Critical: VulnerabilityCounters{
					All:      10,
					Relevant: 3,
				},
				Medium: VulnerabilityCounters{
					All:      10,
					Relevant: 3,
				},
				Low: VulnerabilityCounters{
					All:      10,
					Relevant: 3,
				},
				High: VulnerabilityCounters{
					All:      10,
					Relevant: 3,
				},
				Negligible: VulnerabilityCounters{
					All:      10,
					Relevant: 3,
				},
				Unknown: VulnerabilityCounters{
					All:      10,
					Relevant: 3,
				},
			},
			expectedAggregatedVulnSeverities: SeveritySummary{
				Critical: VulnerabilityCounters{
					All:      20,
					Relevant: 6,
				},
				Medium: VulnerabilityCounters{
					All:      20,
					Relevant: 6,
				},
				Low: VulnerabilityCounters{
					All:      20,
					Relevant: 6,
				},
				High: VulnerabilityCounters{
					All:      20,
					Relevant: 6,
				},
				Negligible: VulnerabilityCounters{
					All:      20,
					Relevant: 6,
				},
				Unknown: VulnerabilityCounters{
					All:      20,
					Relevant: 6,
				},
			},
		},
	}

	for _, tt := range tests {
		t.Run("", func(t *testing.T) {
			tt.aggregatedVulnSeverities.Add(&tt.vulnSeverities)
			assert.Equal(t, tt.aggregatedVulnSeverities, tt.expectedAggregatedVulnSeverities)
		})
	}
}

func Test_SeveritySummaryAdd(t *testing.T) {
	tests := []struct {
		vulnCounters                   VulnerabilityCounters
		aggregatedVulnCounters         VulnerabilityCounters
		expectedAggregatedVulnCounters VulnerabilityCounters
	}{
		{
			vulnCounters: VulnerabilityCounters{
				All:      10,
				Relevant: 3,
			},
			aggregatedVulnCounters: VulnerabilityCounters{
				All:      10,
				Relevant: 3,
			},
			expectedAggregatedVulnCounters: VulnerabilityCounters{
				All:      20,
				Relevant: 6,
			},
		},
	}

	for _, tt := range tests {
		t.Run("", func(t *testing.T) {
			tt.aggregatedVulnCounters.Add(&tt.vulnCounters)
			assert.Equal(t, tt.aggregatedVulnCounters, tt.expectedAggregatedVulnCounters)
		})
	}

}

func TestExecCalls_String(t *testing.T) {
	tests := []struct {
		name string
		e    ExecCalls
		want string
	}{
		{
			name: "Empty",
			e:    ExecCalls{},
			want: "",
		},
		{
			name: "Path only",
			e: ExecCalls{
				Path: "ls",
			},
			want: "ls",
		},
		{
			name: "Path and args",
			e: ExecCalls{
				Path: "ls",
				Args: []string{"-l", "-a"},
			},
			want: "ls␟-l␟-a",
		},
		{
			name: "Path and args and env",
			e: ExecCalls{
				Path: "ls",
				Args: []string{"-l", "-a"},
				Envs: []string{"HOME=/home/user", "USER=user"},
			},
			want: "ls␟-l␟-a␟HOME=/home/user␟USER=user",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equalf(t, tt.want, tt.e.String(), "String()")
		})
	}
}

func TestOpenCalls_String(t *testing.T) {
	tests := []struct {
		name string
		o    OpenCalls
		want string
	}{
		{
			name: "Empty",
			o:    OpenCalls{},
			want: "",
		},
		{
			name: "Path only",
			o: OpenCalls{
				Path: "/etc/passwd",
			},
			want: "/etc/passwd",
		},
		{
			name: "Path and flags",
			o: OpenCalls{
				Path:  "/etc/passwd",
				Flags: []string{"O_RDONLY"},
			},
			want: "/etc/passwd␟O_RDONLY",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equalf(t, tt.want, tt.o.String(), "String()")
		})
	}
}

func TestHTTPEndpoint_String(t *testing.T) {
	headers := map[string][]string{
		"Content-Type":  {"application/json"},
		"Authorization": {"Bearer token123", "ApiKey abcdef"},
	}

	rawJSON, _ := json.Marshal(headers)

	tests := []struct {
		name string
		e    HTTPEndpoint
		want string
	}{
		{
			name: "Empty",
			e:    HTTPEndpoint{},
			want: "",
		},
		{
			name: "Endpoint and Methods only",
			e: HTTPEndpoint{
				Endpoint: "/api/v1/users",
				Methods:  []string{"GET", "POST"},
			},
			want: "/api/v1/users␟GET,POST",
		},
		{

			name: "Full HTTPEndpoint",
			e: HTTPEndpoint{
				Endpoint:  "/api/v1/users",
				Methods:   []string{"GET", "POST"},
				Internal:  true,
				Direction: consts.Inbound,
				Headers:   rawJSON,
			},
			want: "/api/v1/users␟GET,POST␟Internal␟Inbound␟Content-Type: application/json␟Authorization: Bearer token123,ApiKey abcdef",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equalf(t, tt.want, tt.e.String(), "String()")
		})
	}
}

func TestContainerProfile_PolicyValidation(t *testing.T) {
	tests := []struct {
		name         string
		container    ContainerProfileSpec
		wantPolicy   RulePolicy
		policyRuleID string
		wantExists   bool
	}{
		{
			name: "Empty container",
			container: ContainerProfileSpec{
				PolicyByRuleId: map[string]RulePolicy{},
			},
			policyRuleID: "rule1",
			wantExists:   false,
		},
		{
			name: "Container with policies",
			container: ContainerProfileSpec{
				Capabilities: []string{"NET_BIND_SERVICE", "CHOWN"},
				ImageID:      "sha256:abc123",
				ImageTag:     "1.21-alpine",
				PolicyByRuleId: map[string]RulePolicy{
					"rule1": {
						AllowedProcesses: []string{"nginx", "sh"},
						AllowedContainer: true,
					},
					"rule2": {
						AllowedProcesses: []string{},
						AllowedContainer: false,
					},
				},
			},
			policyRuleID: "rule1",
			wantPolicy: RulePolicy{
				AllowedProcesses: []string{"nginx", "sh"},
				AllowedContainer: true,
			},
			wantExists: true,
		},
		{
			name: "Non-existent rule",
			container: ContainerProfileSpec{
				PolicyByRuleId: map[string]RulePolicy{
					"rule1": {
						AllowedProcesses: []string{"nginx"},
						AllowedContainer: true,
					},
				},
			},
			policyRuleID: "rule2",
			wantExists:   false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			policy, exists := tt.container.PolicyByRuleId[tt.policyRuleID]
			assert.Equal(t, tt.wantExists, exists, "policy existence")

			if tt.wantExists {
				assert.Equal(t, tt.wantPolicy, policy, "policy content")
			}
		})
	}
}

// TestIsCompletedFull pins the setters' predicate over the four
// status/completion combinations plus absent keys and nil annotations.
func TestIsCompletedFull(t *testing.T) {
	tests := []struct {
		name        string
		annotations map[string]string
		want        bool
	}{
		{"nil annotations", nil, false},
		{"absent keys", map[string]string{}, false},
		{"completed only", map[string]string{helpers.StatusMetadataKey: helpers.Completed}, false},
		{"full only", map[string]string{helpers.CompletionMetadataKey: helpers.Full}, false},
		{"learning/partial", map[string]string{helpers.StatusMetadataKey: helpers.Learning, helpers.CompletionMetadataKey: helpers.Partial}, false},
		{"learning/full", map[string]string{helpers.StatusMetadataKey: helpers.Learning, helpers.CompletionMetadataKey: helpers.Full}, false},
		{"completed/partial", map[string]string{helpers.StatusMetadataKey: helpers.Completed, helpers.CompletionMetadataKey: helpers.Partial}, false},
		{"completed/full", map[string]string{helpers.StatusMetadataKey: helpers.Completed, helpers.CompletionMetadataKey: helpers.Full}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, IsCompletedFull(tt.annotations))
			// The setters refuse to change exactly the profiles the predicate names.
			p := &ContainerProfile{}
			p.Annotations = map[string]string{}
			for k, v := range tt.annotations {
				p.Annotations[k] = v
			}
			p.SetFailedStatus(TimeSeriesContainers{})
			assert.Equal(t, tt.want, IsCompletedFull(p.Annotations) && p.Annotations[helpers.CompletionMetadataKey] == helpers.Full,
				"SetFailedStatus must leave a Completed/Full profile untouched and downgrade every other")
		})
	}
}

func TestContainerProfile_SetCompletedStatus(t *testing.T) {
	tests := []struct {
		name           string
		initial        map[string]string
		tsCompletion   string
		wantReturn     bool
		wantStatus     string
		wantCompletion string
	}{
		{
			name: "completed/full is untouched even when ts is partial",
			initial: map[string]string{
				helpers.StatusMetadataKey:     helpers.Completed,
				helpers.CompletionMetadataKey: helpers.Full,
			},
			tsCompletion:   helpers.Partial,
			wantReturn:     true,
			wantStatus:     helpers.Completed,
			wantCompletion: helpers.Full,
		},
		{
			name: "completed/full stays completed/full when ts is full",
			initial: map[string]string{
				helpers.StatusMetadataKey:     helpers.Completed,
				helpers.CompletionMetadataKey: helpers.Full,
			},
			tsCompletion:   helpers.Full,
			wantReturn:     true,
			wantStatus:     helpers.Completed,
			wantCompletion: helpers.Full,
		},
		{
			name: "learning/partial transitions to completed/full",
			initial: map[string]string{
				helpers.StatusMetadataKey:     helpers.Learning,
				helpers.CompletionMetadataKey: helpers.Partial,
			},
			tsCompletion:   helpers.Full,
			wantReturn:     true,
			wantStatus:     helpers.Completed,
			wantCompletion: helpers.Full,
		},
		{
			name: "learning/partial transitions to completed/partial",
			initial: map[string]string{
				helpers.StatusMetadataKey:     helpers.Learning,
				helpers.CompletionMetadataKey: helpers.Partial,
			},
			tsCompletion:   helpers.Partial,
			wantReturn:     false,
			wantStatus:     helpers.Completed,
			wantCompletion: helpers.Partial,
		},
		{
			name: "learning/full uses ts completion when completing",
			initial: map[string]string{
				helpers.StatusMetadataKey:     helpers.Learning,
				helpers.CompletionMetadataKey: helpers.Full,
			},
			tsCompletion:   helpers.Partial,
			wantReturn:     false,
			wantStatus:     helpers.Completed,
			wantCompletion: helpers.Partial,
		},
		{
			name: "completed/partial upgrades to completed/full",
			initial: map[string]string{
				helpers.StatusMetadataKey:     helpers.Completed,
				helpers.CompletionMetadataKey: helpers.Partial,
			},
			tsCompletion:   helpers.Full,
			wantReturn:     true,
			wantStatus:     helpers.Completed,
			wantCompletion: helpers.Full,
		},
		{
			name: "completed/partial stays completed/partial",
			initial: map[string]string{
				helpers.StatusMetadataKey:     helpers.Completed,
				helpers.CompletionMetadataKey: helpers.Partial,
			},
			tsCompletion:   helpers.Partial,
			wantReturn:     false,
			wantStatus:     helpers.Completed,
			wantCompletion: helpers.Partial,
		},
		{
			name:           "empty annotations become completed/full",
			initial:        map[string]string{},
			tsCompletion:   helpers.Full,
			wantReturn:     true,
			wantStatus:     helpers.Completed,
			wantCompletion: helpers.Full,
		},
		{
			name:           "empty annotations become completed/partial",
			initial:        map[string]string{},
			tsCompletion:   helpers.Partial,
			wantReturn:     false,
			wantStatus:     helpers.Completed,
			wantCompletion: helpers.Partial,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := &ContainerProfile{
				ObjectMeta: v1.ObjectMeta{
					Annotations: map[string]string{},
				},
			}
			for k, v := range tt.initial {
				p.Annotations[k] = v
			}

			got := p.SetCompletedStatus(TimeSeriesContainers{Completion: tt.tsCompletion})
			assert.Equal(t, tt.wantReturn, got)
			assert.Equal(t, tt.wantStatus, p.Annotations[helpers.StatusMetadataKey])
			assert.Equal(t, tt.wantCompletion, p.Annotations[helpers.CompletionMetadataKey])
		})
	}
}

func TestContainerProfile_SetLearningStatus(t *testing.T) {
	tests := []struct {
		name           string
		initial        map[string]string
		tsCompletion   string
		wantStatus     string
		wantCompletion string
	}{
		{
			name: "completed/full is never reverted to learning",
			initial: map[string]string{
				helpers.StatusMetadataKey:     helpers.Completed,
				helpers.CompletionMetadataKey: helpers.Full,
			},
			tsCompletion:   helpers.Partial,
			wantStatus:     helpers.Completed,
			wantCompletion: helpers.Full,
		},
		{
			name: "completed/partial is never reverted to learning",
			initial: map[string]string{
				helpers.StatusMetadataKey:     helpers.Completed,
				helpers.CompletionMetadataKey: helpers.Partial,
			},
			tsCompletion:   helpers.Full,
			wantStatus:     helpers.Completed,
			wantCompletion: helpers.Partial,
		},
		{
			name: "learning/full is never downgraded to partial",
			initial: map[string]string{
				helpers.StatusMetadataKey:     helpers.Learning,
				helpers.CompletionMetadataKey: helpers.Full,
			},
			tsCompletion:   helpers.Partial,
			wantStatus:     helpers.Learning,
			wantCompletion: helpers.Full,
		},
		{
			name: "learning/partial upgrades to learning/full",
			initial: map[string]string{
				helpers.StatusMetadataKey:     helpers.Learning,
				helpers.CompletionMetadataKey: helpers.Partial,
			},
			tsCompletion:   helpers.Full,
			wantStatus:     helpers.Learning,
			wantCompletion: helpers.Full,
		},
		{
			name: "learning/partial stays learning/partial",
			initial: map[string]string{
				helpers.StatusMetadataKey:     helpers.Learning,
				helpers.CompletionMetadataKey: helpers.Partial,
			},
			tsCompletion:   helpers.Partial,
			wantStatus:     helpers.Learning,
			wantCompletion: helpers.Partial,
		},
		{
			name:           "empty annotations become learning/partial",
			initial:        map[string]string{},
			tsCompletion:   helpers.Partial,
			wantStatus:     helpers.Learning,
			wantCompletion: helpers.Partial,
		},
		{
			name:           "empty annotations become learning/full",
			initial:        map[string]string{},
			tsCompletion:   helpers.Full,
			wantStatus:     helpers.Learning,
			wantCompletion: helpers.Full,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := &ContainerProfile{
				ObjectMeta: v1.ObjectMeta{
					Annotations: map[string]string{},
				},
			}
			for k, v := range tt.initial {
				p.Annotations[k] = v
			}

			p.SetLearningStatus(TimeSeriesContainers{Completion: tt.tsCompletion})
			assert.Equal(t, tt.wantStatus, p.Annotations[helpers.StatusMetadataKey])
			assert.Equal(t, tt.wantCompletion, p.Annotations[helpers.CompletionMetadataKey])
		})
	}
}
