package controller

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	"k8s.io/apimachinery/pkg/labels"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/Marauderrrr/nutanix-lb-operator/internal/nutanix"
)

const (
	labelExcludeFromLB  = "node.kubernetes.io/exclude-from-external-load-balancers"
	taintToBeDeletedCA  = "ToBeDeletedByClusterAutoscaler"
	nutanixProviderPref = "nutanix://"
	vmCacheTTL          = 10 * time.Minute
)

// vmCache remembers node -> VM lookups so steady-state reconciles do not
// hit Prism Central for every node.
type vmCache struct {
	mu      sync.Mutex
	entries map[string]vmCacheEntry
	now     func() time.Time
}

type vmCacheEntry struct {
	vm      *nutanix.VM
	expires time.Time
}

func newVMCache() *vmCache {
	return &vmCache{entries: map[string]vmCacheEntry{}, now: time.Now}
}

func (c *vmCache) get(key string) *nutanix.VM {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.entries[key]
	if !ok || c.now().After(e.expires) {
		return nil
	}
	return e.vm
}

func (c *vmCache) put(key string, vm *nutanix.VM) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.entries[key] = vmCacheEntry{vm: vm, expires: c.now().Add(vmCacheTTL)}
}

// eligibleNode reports whether a node may receive load balancer traffic.
func eligibleNode(n *corev1.Node) bool {
	if n.DeletionTimestamp != nil {
		return false
	}
	if _, ok := n.Labels[labelExcludeFromLB]; ok {
		return false
	}
	for _, t := range n.Spec.Taints {
		if t.Key == taintToBeDeletedCA {
			return false
		}
	}
	for _, c := range n.Status.Conditions {
		if c.Type == corev1.NodeReady {
			return c.Status == corev1.ConditionTrue
		}
	}
	return false
}

// selectNodes returns the nodes that should back the Service, sorted by name.
func (r *ServiceReconciler) selectNodes(ctx context.Context, svc *corev1.Service, cfg *serviceConfig) ([]corev1.Node, error) {
	var nodes corev1.NodeList
	if err := r.List(ctx, &nodes); err != nil {
		return nil, err
	}
	var out []corev1.Node
	for i := range nodes.Items {
		n := &nodes.Items[i]
		if eligibleNode(n) && cfg.NodeSelector.Matches(labels.Set(n.Labels)) {
			out = append(out, *n)
		}
	}

	// With externalTrafficPolicy=Local only nodes running a ready endpoint
	// can serve traffic. Fall back to every node when no endpoint is ready
	// yet so the session keeps a valid target list; health checks fail on
	// those nodes until pods come up.
	if svc.Spec.ExternalTrafficPolicy == corev1.ServiceExternalTrafficPolicyLocal && cfg.TargetMode == TargetModeNICs {
		withEP, err := r.nodesWithReadyEndpoints(ctx, svc)
		if err != nil {
			return nil, err
		}
		if len(withEP) > 0 {
			filtered := out[:0]
			for _, n := range out {
				if withEP[n.Name] {
					filtered = append(filtered, n)
				}
			}
			out = filtered
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

func (r *ServiceReconciler) nodesWithReadyEndpoints(ctx context.Context, svc *corev1.Service) (map[string]bool, error) {
	var slices discoveryv1.EndpointSliceList
	if err := r.List(ctx, &slices, client.InNamespace(svc.Namespace),
		client.MatchingLabels{discoveryv1.LabelServiceName: svc.Name}); err != nil {
		return nil, err
	}
	out := map[string]bool{}
	for _, s := range slices.Items {
		for _, ep := range s.Endpoints {
			if ep.NodeName == nil {
				continue
			}
			if ep.Conditions.Ready != nil && !*ep.Conditions.Ready {
				continue
			}
			out[*ep.NodeName] = true
		}
	}
	return out, nil
}

// vmForNode finds the Nutanix VM backing a node.
func (r *ServiceReconciler) vmForNode(ctx context.Context, n *corev1.Node) (*nutanix.VM, error) {
	if vm := r.vms.get(n.Name); vm != nil {
		return vm, nil
	}
	var (
		vm  *nutanix.VM
		err error
	)
	switch {
	case n.Annotations[AnnNodeVMUUID] != "":
		vm, err = r.Nutanix.GetVM(ctx, n.Annotations[AnnNodeVMUUID])
	case strings.HasPrefix(n.Spec.ProviderID, nutanixProviderPref):
		vm, err = r.Nutanix.GetVM(ctx, strings.TrimPrefix(n.Spec.ProviderID, nutanixProviderPref))
	default:
		vm, err = r.Nutanix.FindVMByName(ctx, n.Name)
	}
	if err != nil {
		return nil, fmt.Errorf("node %s: %w", n.Name, err)
	}
	r.vms.put(n.Name, vm)
	return vm, nil
}

// pickNIC chooses which NIC of a node VM to target.
func pickNIC(vm *nutanix.VM, n *corev1.Node, targetSubnet string) (string, error) {
	if len(vm.NICs) == 0 {
		return "", fmt.Errorf("VM %s has no NICs", vm.ExtID)
	}
	if targetSubnet != "" {
		for _, nic := range vm.NICs {
			if nic.SubnetExtID == targetSubnet {
				return nic.ExtID, nil
			}
		}
		return "", fmt.Errorf("VM %s has no NIC in subnet %s", vm.ExtID, targetSubnet)
	}
	internal := map[string]bool{}
	for _, a := range n.Status.Addresses {
		if a.Type == corev1.NodeInternalIP {
			internal[a.Address] = true
		}
	}
	for _, nic := range vm.NICs {
		for _, ip := range nic.IPs {
			if internal[ip] {
				return nic.ExtID, nil
			}
		}
	}
	return vm.NICs[0].ExtID, nil
}

// resolveBackends turns the eligible nodes (or categories) into targets.
// Nodes that cannot be mapped are skipped and reported in skipped.
func (r *ServiceReconciler) resolveBackends(ctx context.Context, svc *corev1.Service, cfg *serviceConfig) (b backends, skipped []string, err error) {
	if cfg.TargetMode == TargetModeCategory {
		for _, kv := range cfg.Categories {
			id, err := r.Nutanix.ResolveCategory(ctx, kv.Key, kv.Value)
			if err != nil {
				if errors.Is(err, nutanix.ErrNotFound) {
					return b, nil, fmt.Errorf("category %s=%s does not exist in Prism Central", kv.Key, kv.Value)
				}
				return b, nil, err
			}
			b.categoryIDs = append(b.categoryIDs, id)
		}
		return b, nil, nil
	}

	nodes, err := r.selectNodes(ctx, svc, cfg)
	if err != nil {
		return b, nil, err
	}
	for i := range nodes {
		n := &nodes[i]
		vm, err := r.vmForNode(ctx, n)
		if err != nil {
			skipped = append(skipped, err.Error())
			continue
		}
		nic, err := pickNIC(vm, n, cfg.TargetSubnet)
		if err != nil {
			skipped = append(skipped, fmt.Sprintf("node %s: %v", n.Name, err))
			continue
		}
		b.nics = append(b.nics, nicRef{VM: vm.ExtID, NIC: nic})
	}
	return b, skipped, nil
}
