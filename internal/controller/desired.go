package controller

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"sort"
	"strings"

	corev1 "k8s.io/api/core/v1"

	"github.com/Marauderrrr/nutanix-lb-operator/internal/nutanix"
)

const (
	managedByValue = "nutanix-lb-operator"
	maxNameLen     = 80
)

// sessionMeta is what the operator encodes in a session's description so it
// can find and own its sessions without any local state.
type sessionMeta struct {
	Cluster string
	Service string // namespace/name
	UID     string
	PortKey string // e.g. tcp-443
}

func (m sessionMeta) String() string {
	return fmt.Sprintf("managed-by=%s;cluster=%s;service=%s;uid=%s;port=%s",
		managedByValue, m.Cluster, m.Service, m.UID, m.PortKey)
}

// parseMeta returns the metadata of an operator-owned session description.
func parseMeta(desc string) (sessionMeta, bool) {
	kv := map[string]string{}
	for _, part := range strings.Split(desc, ";") {
		if k, v, ok := strings.Cut(part, "="); ok {
			kv[strings.TrimSpace(k)] = strings.TrimSpace(v)
		}
	}
	if kv["managed-by"] != managedByValue || kv["uid"] == "" {
		return sessionMeta{}, false
	}
	return sessionMeta{Cluster: kv["cluster"], Service: kv["service"], UID: kv["uid"], PortKey: kv["port"]}, true
}

func portKey(p corev1.ServicePort) string {
	return fmt.Sprintf("%s-%d", strings.ToLower(string(p.Protocol)), p.Port)
}

// sessionName builds a readable, bounded, unique-per-port session name.
func sessionName(cluster string, svc *corev1.Service, p corev1.ServicePort) string {
	name := fmt.Sprintf("k8s-%s-%s-%s-%s", cluster, svc.Namespace, svc.Name, portKey(p))
	if len(name) <= maxNameLen {
		return name
	}
	sum := sha256.Sum256([]byte(name))
	h := hex.EncodeToString(sum[:])[:8]
	return name[:maxNameLen-9] + "-" + h
}

// backends is the resolved backend set for a Service.
type backends struct {
	// nics are the node VM NICs to target (nics mode).
	nics []nicRef
	// categoryIDs are resolved category ext IDs (category mode).
	categoryIDs []string
}

type nicRef struct {
	VM, NIC string
}

// desiredSession builds the session the operator wants for one Service port.
// vipIP, when set, pins the VIP (static). Otherwise the VIP is dynamic.
func desiredSession(opts *Options, cfg *serviceConfig, svc *corev1.Service, p corev1.ServicePort, b backends, vipIP string) *nutanix.Session {
	s := &nutanix.Session{
		Name: sessionName(opts.ClusterName, svc, p),
		Description: sessionMeta{
			Cluster: opts.ClusterName,
			Service: svc.Namespace + "/" + svc.Name,
			UID:     string(svc.UID),
			PortKey: portKey(p),
		}.String(),
		VPCExtID: cfg.VPC,
		Protocol: nutanix.Protocol(p.Protocol),
		Ports:    []nutanix.PortRange{{Start: int(p.Port), End: int(p.Port)}},
		VIP:      nutanix.VIP{SubnetExtID: cfg.VIPSubnet, IP: vipIP, Static: vipIP != ""},
		HealthCheck: nutanix.HealthCheck{
			IntervalSecs:     cfg.HealthCheck.IntervalSecs,
			TimeoutSecs:      cfg.HealthCheck.TimeoutSecs,
			SuccessThreshold: cfg.HealthCheck.SuccessThreshold,
			FailureThreshold: cfg.HealthCheck.FailureThreshold,
		},
	}
	port := int(p.NodePort)
	switch cfg.TargetMode {
	case TargetModeCategory:
		s.CategoryTargets = []nutanix.CategoryTarget{{CategoryExtIDs: append([]string(nil), b.categoryIDs...), Port: port}}
	default:
		for _, n := range b.nics {
			s.NicTargets = append(s.NicTargets, nutanix.NicTarget{VMExtID: n.VM, NicExtID: n.NIC, Port: port})
		}
		sortTargets(s.NicTargets)
	}
	return s
}

func sortTargets(t []nutanix.NicTarget) {
	sort.Slice(t, func(i, j int) bool {
		if t[i].VMExtID != t[j].VMExtID {
			return t[i].VMExtID < t[j].VMExtID
		}
		return t[i].NicExtID < t[j].NicExtID
	})
}

// supportedPorts returns the Service ports Flow LB can serve (TCP/UDP).
func supportedPorts(svc *corev1.Service) (ok []corev1.ServicePort, unsupported []corev1.ServicePort) {
	for _, p := range svc.Spec.Ports {
		switch p.Protocol {
		case corev1.ProtocolTCP, corev1.ProtocolUDP, "":
			if p.Protocol == "" {
				p.Protocol = corev1.ProtocolTCP
			}
			ok = append(ok, p)
		default:
			unsupported = append(unsupported, p)
		}
	}
	return ok, unsupported
}

// needsRecreate reports changes Nutanix may not allow in place.
func needsRecreate(want, have *nutanix.Session) bool {
	return want.VPCExtID != have.VPCExtID
}

// needsUpdate compares the operator-managed fields of two sessions.
func needsUpdate(want, have *nutanix.Session) bool {
	if want.Name != have.Name || want.Description != have.Description || want.Protocol != have.Protocol {
		return true
	}
	if !equalPorts(want.Ports, have.Ports) {
		return true
	}
	if want.VIP.SubnetExtID != have.VIP.SubnetExtID {
		return true
	}
	if want.VIP.Static && want.VIP.IP != have.VIP.IP {
		return true
	}
	if !want.VIP.Static && have.VIP.Static {
		return true
	}
	if !equalNicTargets(want.NicTargets, have.NicTargets) {
		return true
	}
	if !equalCategoryTargets(want.CategoryTargets, have.CategoryTargets) {
		return true
	}
	hw, hh := want.HealthCheck, have.HealthCheck
	if (hw.IntervalSecs > 0 && hw.IntervalSecs != hh.IntervalSecs) ||
		(hw.TimeoutSecs > 0 && hw.TimeoutSecs != hh.TimeoutSecs) ||
		(hw.SuccessThreshold > 0 && hw.SuccessThreshold != hh.SuccessThreshold) ||
		(hw.FailureThreshold > 0 && hw.FailureThreshold != hh.FailureThreshold) {
		return true
	}
	return false
}

func equalPorts(a, b []nutanix.PortRange) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func equalNicTargets(a, b []nutanix.NicTarget) bool {
	if len(a) != len(b) {
		return false
	}
	key := func(t nutanix.NicTarget) string { return fmt.Sprintf("%s/%s/%d", t.VMExtID, t.NicExtID, t.Port) }
	seen := map[string]int{}
	for _, t := range a {
		seen[key(t)]++
	}
	for _, t := range b {
		seen[key(t)]--
	}
	for _, n := range seen {
		if n != 0 {
			return false
		}
	}
	return true
}

func equalCategoryTargets(a, b []nutanix.CategoryTarget) bool {
	if len(a) != len(b) {
		return false
	}
	norm := func(c nutanix.CategoryTarget) string {
		ids := append([]string(nil), c.CategoryExtIDs...)
		sort.Strings(ids)
		return fmt.Sprintf("%s:%d", strings.Join(ids, ","), c.Port)
	}
	as, bs := make([]string, len(a)), make([]string, len(b))
	for i := range a {
		as[i] = norm(a[i])
	}
	for i := range b {
		bs[i] = norm(b[i])
	}
	sort.Strings(as)
	sort.Strings(bs)
	for i := range as {
		if as[i] != bs[i] {
			return false
		}
	}
	return true
}
