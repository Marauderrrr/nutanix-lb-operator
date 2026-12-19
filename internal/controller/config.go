package controller

import (
	"fmt"
	"strconv"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/labels"
)

// Annotation keys a Service can set to override operator defaults.
const (
	annotationPrefix = "lb.nutanix.com/"

	// AnnVPC is the UUID of the Flow VPC the load balancer lives in.
	AnnVPC = annotationPrefix + "vpc"
	// AnnVIPSubnet is the UUID of the subnet the VIP is allocated from. Use
	// an overlay subnet for an internal LB or the VPC's external subnet for
	// an external LB.
	AnnVIPSubnet = annotationPrefix + "vip-subnet"
	// AnnVIP requests a specific VIP address (same as spec.loadBalancerIP).
	AnnVIP = annotationPrefix + "vip"
	// AnnSharedVIP ("true" by default) gives every port of the Service the
	// same VIP. Set to "false" to let each port get its own VIP.
	AnnSharedVIP = annotationPrefix + "shared-vip"
	// AnnTargetMode is "nics" (default; node VM NICs are listed explicitly)
	// or "category" (Nutanix picks every VM carrying AnnTargetCategory).
	AnnTargetMode = annotationPrefix + "target-mode"
	// AnnTargetCategory is one or more key=value pairs, comma separated, used
	// in category mode. A VM must carry all of them.
	AnnTargetCategory = annotationPrefix + "target-category"
	// AnnTargetSubnet picks which NIC of each node VM to target, by subnet
	// UUID. By default the NIC holding the node's InternalIP is used.
	AnnTargetSubnet = annotationPrefix + "target-subnet"
	// AnnNodeSelector restricts backends to nodes matching a label selector.
	AnnNodeSelector = annotationPrefix + "node-selector"
	// Health check tuning.
	AnnHCInterval         = annotationPrefix + "health-check-interval"
	AnnHCTimeout          = annotationPrefix + "health-check-timeout"
	AnnHCHealthyThreshold = annotationPrefix + "health-check-healthy-threshold"
	AnnHCUnhealthyThresh  = annotationPrefix + "health-check-unhealthy-threshold"

	// AnnNodeVMUUID can be put on a Node to map it to a Nutanix VM when the
	// node has no nutanix:// providerID and its name differs from the VM's.
	AnnNodeVMUUID = annotationPrefix + "vm-uuid"

	// Finalizer guarantees Nutanix sessions are removed before the Service.
	Finalizer = "lb.nutanix.com/cleanup"

	// DefaultLoadBalancerClass is the spec.loadBalancerClass this operator
	// serves by default.
	DefaultLoadBalancerClass = "nutanix.com/flow-lb"
)

// TargetMode selects how backends are configured.
type TargetMode string

const (
	TargetModeNICs     TargetMode = "nics"
	TargetModeCategory TargetMode = "category"
)

// Options are the operator-wide settings (flags).
type Options struct {
	// ClusterName namespaces sessions so several clusters can share a PC.
	ClusterName string
	// LoadBalancerClass is the class this operator serves.
	LoadBalancerClass string
	// HandleDefaultClass also serves LoadBalancer Services with no class.
	// Only enable this when no other LB implementation (e.g. Cilium LB IPAM)
	// is active.
	HandleDefaultClass bool

	DefaultVPC          string
	DefaultVIPSubnet    string
	DefaultTargetSubnet string
	DefaultTargetMode   TargetMode
	DefaultCategory     string
	DefaultHealthCheck  HealthCheckSpec
}

// HealthCheckSpec mirrors nutanix.HealthCheck for configuration.
type HealthCheckSpec struct {
	IntervalSecs, TimeoutSecs, SuccessThreshold, FailureThreshold int
}

// serviceConfig is the effective configuration for one Service.
type serviceConfig struct {
	VPC          string
	VIPSubnet    string
	StaticVIP    string
	SharedVIP    bool
	TargetMode   TargetMode
	Categories   []keyValue
	TargetSubnet string
	NodeSelector labels.Selector
	HealthCheck  HealthCheckSpec
}

type keyValue struct{ Key, Value string }

func parseCategories(s string) ([]keyValue, error) {
	var out []keyValue
	for _, part := range strings.Split(s, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		k, v, ok := strings.Cut(part, "=")
		if !ok {
			k, v, ok = strings.Cut(part, ":")
		}
		if !ok || strings.TrimSpace(k) == "" || strings.TrimSpace(v) == "" {
			return nil, fmt.Errorf("category %q must be key=value", part)
		}
		out = append(out, keyValue{strings.TrimSpace(k), strings.TrimSpace(v)})
	}
	return out, nil
}

// resolveConfig merges Service annotations over operator defaults.
func (o *Options) resolveConfig(svc *corev1.Service) (*serviceConfig, error) {
	a := svc.Annotations
	get := func(key, def string) string {
		if v, ok := a[key]; ok && strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
		return def
	}
	cfg := &serviceConfig{
		VPC:          get(AnnVPC, o.DefaultVPC),
		VIPSubnet:    get(AnnVIPSubnet, o.DefaultVIPSubnet),
		StaticVIP:    get(AnnVIP, svc.Spec.LoadBalancerIP), //nolint:staticcheck // loadBalancerIP is deprecated but still widely used
		TargetMode:   TargetMode(get(AnnTargetMode, string(o.DefaultTargetMode))),
		TargetSubnet: get(AnnTargetSubnet, o.DefaultTargetSubnet),
		HealthCheck:  o.DefaultHealthCheck,
		SharedVIP:    true,
	}
	if cfg.TargetMode == "" {
		cfg.TargetMode = TargetModeNICs
	}
	if cfg.VPC == "" {
		return nil, fmt.Errorf("no VPC: set annotation %s or the --default-vpc flag", AnnVPC)
	}
	if cfg.VIPSubnet == "" {
		return nil, fmt.Errorf("no VIP subnet: set annotation %s or the --default-vip-subnet flag", AnnVIPSubnet)
	}
	if v, ok := a[AnnSharedVIP]; ok {
		b, err := strconv.ParseBool(strings.TrimSpace(v))
		if err != nil {
			return nil, fmt.Errorf("annotation %s: %w", AnnSharedVIP, err)
		}
		cfg.SharedVIP = b
	}
	switch cfg.TargetMode {
	case TargetModeNICs:
	case TargetModeCategory:
		cats, err := parseCategories(get(AnnTargetCategory, o.DefaultCategory))
		if err != nil {
			return nil, err
		}
		if len(cats) == 0 {
			return nil, fmt.Errorf("target mode category needs annotation %s or the --default-target-category flag", AnnTargetCategory)
		}
		cfg.Categories = cats
	default:
		return nil, fmt.Errorf("annotation %s must be %q or %q", AnnTargetMode, TargetModeNICs, TargetModeCategory)
	}
	cfg.NodeSelector = labels.Everything()
	if s := get(AnnNodeSelector, ""); s != "" {
		sel, err := labels.Parse(s)
		if err != nil {
			return nil, fmt.Errorf("annotation %s: %w", AnnNodeSelector, err)
		}
		cfg.NodeSelector = sel
	}
	for key, dst := range map[string]*int{
		AnnHCInterval:         &cfg.HealthCheck.IntervalSecs,
		AnnHCTimeout:          &cfg.HealthCheck.TimeoutSecs,
		AnnHCHealthyThreshold: &cfg.HealthCheck.SuccessThreshold,
		AnnHCUnhealthyThresh:  &cfg.HealthCheck.FailureThreshold,
	} {
		if v, ok := a[key]; ok {
			n, err := strconv.Atoi(strings.TrimSpace(v))
			if err != nil || n <= 0 {
				return nil, fmt.Errorf("annotation %s must be a positive integer", key)
			}
			*dst = n
		}
	}
	return cfg, nil
}

// manages reports whether this operator owns the Service.
func (o *Options) manages(svc *corev1.Service) bool {
	if svc.Spec.Type != corev1.ServiceTypeLoadBalancer {
		return false
	}
	if svc.Spec.LoadBalancerClass == nil {
		return o.HandleDefaultClass
	}
	return *svc.Spec.LoadBalancerClass == o.LoadBalancerClass
}
