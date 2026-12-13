package endpoint

import (
	"context"
	"fmt"

	"github.com/kubescape/storage/pkg/apis/softwarecomposition/v1beta1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// networkPolicyReader is reader with the generated NetworkPolicies, for a
// storage that serves generatednetworkpolicies. With disableVirtualCRDs it
// does not, and the endpoint uses reader alone, without those tools.
type networkPolicyReader struct {
	*reader
	generatedNetworkPolicies listGetter
}

func (r *networkPolicyReader) ListGeneratedNetworkPolicies(ctx context.Context, namespace string, opts metav1.ListOptions) (*v1beta1.GeneratedNetworkPolicyList, error) {
	if err := r.authorize(ctx, "list", "generatednetworkpolicies", namespace, ""); err != nil {
		return nil, err
	}
	obj, err := r.list(readContext(ctx, "list", "generatednetworkpolicies", namespace, ""), r.generatedNetworkPolicies, opts)
	if err != nil {
		return nil, err
	}
	out := &v1beta1.GeneratedNetworkPolicyList{}
	if err := r.scheme.Convert(obj, out, nil); err != nil {
		return nil, fmt.Errorf("convert generated network policies: %w", err)
	}
	return out, nil
}

func (r *networkPolicyReader) GetGeneratedNetworkPolicy(ctx context.Context, namespace, name string) (*v1beta1.GeneratedNetworkPolicy, error) {
	if err := r.authorize(ctx, "get", "generatednetworkpolicies", namespace, name); err != nil {
		return nil, err
	}
	obj, err := r.generatedNetworkPolicies.Get(readContext(ctx, "get", "generatednetworkpolicies", namespace, name), name, &metav1.GetOptions{})
	if err != nil {
		return nil, err
	}
	out := &v1beta1.GeneratedNetworkPolicy{}
	if err := r.scheme.Convert(obj, out, nil); err != nil {
		return nil, fmt.Errorf("convert generated network policy: %w", err)
	}
	return out, nil
}
