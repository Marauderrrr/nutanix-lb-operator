package controller

import (
	"context"
	"fmt"
	"testing"

	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/record"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	"github.com/Marauderrrr/nutanix-lb-operator/internal/nutanix"
)

const (
	vpc       = "vpc-1"
	vipSubnet = "subnet-vip"
	nodeNet   = "subnet-nodes"
)

type env struct {
	t    *testing.T
	c    client.Client
	ntnx *nutanix.Fake
	r    *ServiceReconciler
}

func newEnv(t *testing.T, objs ...client.Object) *env {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	c := fake.NewClientBuilder().WithScheme(scheme).
		WithStatusSubresource(&corev1.Service{}).
		WithObjects(objs...).Build()
	f := nutanix.NewFake()
	r := &ServiceReconciler{
		Client:   c,
		Nutanix:  f,
		Recorder: record.NewFakeRecorder(1000),
		Opts: Options{
			ClusterName:       "test",
			LoadBalancerClass: DefaultLoadBalancerClass,
			DefaultVPC:        vpc,
			DefaultVIPSubnet:  vipSubnet,
			DefaultTargetMode: TargetModeNICs,
		},
	}
	return &env{t: t, c: c, ntnx: f, r: r}
}

// addNode creates a Node and its backing VM in the fake.
func (e *env) addNode(name string, ready bool, labels map[string]string) {
	e.t.Helper()
	vmID := "vm-" + name
	nicID := "nic-" + name
	ip := fmt.Sprintf("192.168.10.%d", len(e.ntnx.VMs)+10)
	e.ntnx.VMs[vmID] = &nutanix.VM{ExtID: vmID, Name: name, NICs: []nutanix.NIC{
		{ExtID: "mgmt-" + name, SubnetExtID: "subnet-mgmt", IPs: []string{"172.16.0.1"}},
		{ExtID: nicID, SubnetExtID: nodeNet, IPs: []string{ip}},
	}}
	status := corev1.ConditionFalse
	if ready {
		status = corev1.ConditionTrue
	}
	n := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: name, Labels: labels},
		Spec:       corev1.NodeSpec{ProviderID: "nutanix://" + vmID},
		Status: corev1.NodeStatus{
			Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: status}},
			Addresses:  []corev1.NodeAddress{{Type: corev1.NodeInternalIP, Address: ip}},
		},
	}
	if err := e.c.Create(context.Background(), n); err != nil {
		e.t.Fatal(err)
	}
}

func lbService(name string, ports ...corev1.ServicePort) *corev1.Service {
	return &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default", UID: types.UID("uid-" + name)},
		Spec: corev1.ServiceSpec{
			Type:              corev1.ServiceTypeLoadBalancer,
			LoadBalancerClass: ptr.To(DefaultLoadBalancerClass),
			Ports:             ports,
		},
	}
}

func port(name string, proto corev1.Protocol, p, nodePort int32) corev1.ServicePort {
	return corev1.ServicePort{Name: name, Protocol: proto, Port: p, NodePort: nodePort}
}

// reconcile runs the reconciler until it stops asking to be requeued.
func (e *env) reconcile(name string) {
	e.t.Helper()
	req := ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "default", Name: name}}
	for i := 0; i < 20; i++ {
		res, err := e.r.Reconcile(context.Background(), req)
		if err != nil {
			e.t.Fatalf("reconcile: %v", err)
		}
		if res.RequeueAfter == 0 {
			return
		}
	}
	e.t.Fatal("reconcile did not converge")
}

func (e *env) svc(name string) *corev1.Service {
	e.t.Helper()
	s := &corev1.Service{}
	if err := e.c.Get(context.Background(), types.NamespacedName{Namespace: "default", Name: name}, s); err != nil {
		e.t.Fatal(err)
	}
	return s
}

func (e *env) sessions() []nutanix.Session {
	s, _ := e.ntnx.ListSessions(context.Background())
	return s
}

func TestCreateMultiPortSharesVIP(t *testing.T) {
	e := newEnv(t, lbService("web", port("http", corev1.ProtocolTCP, 80, 30080), port("dns", corev1.ProtocolUDP, 53, 30053)))
	e.addNode("n1", true, nil)
	e.addNode("n2", true, nil)
	e.addNode("n3", false, nil)                                          // not ready
	e.addNode("n4", true, map[string]string{labelExcludeFromLB: "true"}) // excluded

	e.reconcile("web")

	ss := e.sessions()
	if len(ss) != 2 {
		t.Fatalf("want 2 sessions, got %d: %+v", len(ss), ss)
	}
	byKey := map[string]nutanix.Session{}
	for _, s := range ss {
		m, ok := parseMeta(s.Description)
		if !ok || m.UID != "uid-web" || m.Cluster != "test" {
			t.Fatalf("bad metadata %q", s.Description)
		}
		byKey[m.PortKey] = s
	}
	tcp, udp := byKey["tcp-80"], byKey["udp-53"]
	if tcp.Protocol != nutanix.ProtocolTCP || udp.Protocol != nutanix.ProtocolUDP {
		t.Fatalf("protocols: %s %s", tcp.Protocol, udp.Protocol)
	}
	if tcp.VIP.IP == "" || tcp.VIP.IP != udp.VIP.IP {
		t.Fatalf("VIP should be shared: %q vs %q", tcp.VIP.IP, udp.VIP.IP)
	}
	if tcp.VIP.Static || !udp.VIP.Static {
		t.Fatalf("first port should be dynamic and the rest static: %+v %+v", tcp.VIP, udp.VIP)
	}
	if tcp.VPCExtID != vpc || tcp.VIP.SubnetExtID != vipSubnet {
		t.Fatalf("vpc/subnet: %+v", tcp)
	}
	if len(tcp.NicTargets) != 2 {
		t.Fatalf("want 2 targets, got %+v", tcp.NicTargets)
	}
	for _, nt := range tcp.NicTargets {
		if nt.Port != 30080 || nt.NicExtID[:4] != "nic-" {
			t.Fatalf("target should be node NIC on nodePort: %+v", nt)
		}
	}
	if udp.NicTargets[0].Port != 30053 {
		t.Fatalf("udp target port: %+v", udp.NicTargets)
	}

	svc := e.svc("web")
	if !controllerutil.ContainsFinalizer(svc, Finalizer) {
		t.Fatal("finalizer missing")
	}
	if len(svc.Status.LoadBalancer.Ingress) != 1 || svc.Status.LoadBalancer.Ingress[0].IP != tcp.VIP.IP {
		t.Fatalf("status: %+v", svc.Status.LoadBalancer)
	}

	// A second pass changes nothing.
	calls := e.ntnx.Calls["create"] + e.ntnx.Calls["update"] + e.ntnx.Calls["delete"]
	e.reconcile("web")
	if got := e.ntnx.Calls["create"] + e.ntnx.Calls["update"] + e.ntnx.Calls["delete"]; got != calls {
		t.Fatalf("steady state made %d extra calls", got-calls)
	}
}

func TestUpdateOnNodeAndPortChanges(t *testing.T) {
	e := newEnv(t, lbService("web", port("http", corev1.ProtocolTCP, 80, 30080)))
	e.addNode("n1", true, nil)
	e.reconcile("web")
	vip := e.sessions()[0].VIP.IP

	// New node joins: the session is updated in place, VIP unchanged.
	e.addNode("n2", true, nil)
	e.reconcile("web")
	ss := e.sessions()
	if len(ss) != 1 || len(ss[0].NicTargets) != 2 || ss[0].VIP.IP != vip {
		t.Fatalf("after node add: %+v", ss)
	}
	if e.ntnx.Calls["update"] != 1 {
		t.Fatalf("want 1 update, got %d", e.ntnx.Calls["update"])
	}

	// Port 80 -> 8080 and add 443: old session deleted, new ones keep the VIP.
	svc := e.svc("web")
	svc.Spec.Ports = []corev1.ServicePort{port("http", corev1.ProtocolTCP, 8080, 30080), port("https", corev1.ProtocolTCP, 443, 30443)}
	if err := e.c.Update(context.Background(), svc); err != nil {
		t.Fatal(err)
	}
	e.reconcile("web")
	ss = e.sessions()
	if len(ss) != 2 {
		t.Fatalf("want 2 sessions, got %+v", ss)
	}
	for _, s := range ss {
		if s.Ports[0].Start == 80 {
			t.Fatal("old port session not deleted")
		}
		if s.VIP.IP != ss[0].VIP.IP {
			t.Fatalf("VIP not shared after port change: %+v", ss)
		}
	}

	// Health check annotation triggers an update.
	svc = e.svc("web")
	svc.Annotations = map[string]string{AnnHCInterval: "7"}
	if err := e.c.Update(context.Background(), svc); err != nil {
		t.Fatal(err)
	}
	e.reconcile("web")
	for _, s := range e.sessions() {
		if s.HealthCheck.IntervalSecs != 7 {
			t.Fatalf("health check not applied: %+v", s.HealthCheck)
		}
	}
}

func TestDeleteServiceRemovesSessions(t *testing.T) {
	e := newEnv(t, lbService("web", port("http", corev1.ProtocolTCP, 80, 30080), port("https", corev1.ProtocolTCP, 443, 30443)))
	e.addNode("n1", true, nil)
	e.reconcile("web")
	if len(e.sessions()) != 2 {
		t.Fatal("setup failed")
	}
	if err := e.c.Delete(context.Background(), e.svc("web")); err != nil {
		t.Fatal(err)
	}
	e.reconcile("web")
	if n := len(e.sessions()); n != 0 {
		t.Fatalf("want 0 sessions, got %d", n)
	}
	err := e.c.Get(context.Background(), types.NamespacedName{Namespace: "default", Name: "web"}, &corev1.Service{})
	if err == nil {
		t.Fatal("service should be gone once the finalizer is removed")
	}
}

func TestSwitchingAwayCleansUp(t *testing.T) {
	e := newEnv(t, lbService("web", port("http", corev1.ProtocolTCP, 80, 30080)))
	e.addNode("n1", true, nil)
	e.reconcile("web")

	svc := e.svc("web")
	svc.Spec.Type = corev1.ServiceTypeClusterIP
	svc.Spec.LoadBalancerClass = nil
	svc.Spec.Ports[0].NodePort = 0
	if err := e.c.Update(context.Background(), svc); err != nil {
		t.Fatal(err)
	}
	e.reconcile("web")
	if len(e.sessions()) != 0 {
		t.Fatal("sessions should be deleted")
	}
	svc = e.svc("web")
	if controllerutil.ContainsFinalizer(svc, Finalizer) || len(svc.Status.LoadBalancer.Ingress) != 0 {
		t.Fatalf("finalizer/status not cleaned: %+v", svc)
	}
}

func TestIgnoresOtherClasses(t *testing.T) {
	other := lbService("cilium", port("http", corev1.ProtocolTCP, 80, 30080))
	other.Spec.LoadBalancerClass = nil // e.g. served by Cilium LB IPAM
	e := newEnv(t, other)
	e.addNode("n1", true, nil)
	e.reconcile("cilium")
	if len(e.sessions()) != 0 || controllerutil.ContainsFinalizer(e.svc("cilium"), Finalizer) {
		t.Fatal("must not touch Services of other classes")
	}

	// With --handle-default-class it is served.
	e.r.Opts.HandleDefaultClass = true
	e.reconcile("cilium")
	if len(e.sessions()) != 1 {
		t.Fatal("default class should be served when enabled")
	}
}

func TestStaticVIPAndPerPortVIPs(t *testing.T) {
	s := lbService("static", port("a", corev1.ProtocolTCP, 80, 30080), port("b", corev1.ProtocolTCP, 81, 30081))
	s.Annotations = map[string]string{AnnVIP: "10.9.9.9"}
	p := lbService("perport", port("a", corev1.ProtocolTCP, 80, 31080), port("b", corev1.ProtocolTCP, 81, 31081))
	p.Annotations = map[string]string{AnnSharedVIP: "false"}
	e := newEnv(t, s, p)
	e.addNode("n1", true, nil)

	e.reconcile("static")
	for _, ss := range e.sessions() {
		if !ss.VIP.Static || ss.VIP.IP != "10.9.9.9" {
			t.Fatalf("static VIP not used: %+v", ss.VIP)
		}
	}
	if ing := e.svc("static").Status.LoadBalancer.Ingress; len(ing) != 1 || ing[0].IP != "10.9.9.9" {
		t.Fatalf("status: %+v", ing)
	}

	e.reconcile("perport")
	ing := e.svc("perport").Status.LoadBalancer.Ingress
	if len(ing) != 2 || ing[0].IP == ing[1].IP || len(ing[0].Ports) != 1 {
		t.Fatalf("want two VIPs with ports in status, got %+v", ing)
	}
}

func TestLocalTrafficPolicyTargetsEndpointNodes(t *testing.T) {
	s := lbService("local", port("http", corev1.ProtocolTCP, 80, 30080))
	s.Spec.ExternalTrafficPolicy = corev1.ServiceExternalTrafficPolicyLocal
	slice := &discoveryv1.EndpointSlice{
		ObjectMeta:  metav1.ObjectMeta{Name: "local-abc", Namespace: "default", Labels: map[string]string{discoveryv1.LabelServiceName: "local"}},
		AddressType: discoveryv1.AddressTypeIPv4,
		Endpoints: []discoveryv1.Endpoint{
			{Addresses: []string{"10.1.0.5"}, NodeName: ptr.To("n2"), Conditions: discoveryv1.EndpointConditions{Ready: ptr.To(true)}},
			{Addresses: []string{"10.1.0.6"}, NodeName: ptr.To("n3"), Conditions: discoveryv1.EndpointConditions{Ready: ptr.To(false)}},
		},
	}
	e := newEnv(t, s, slice)
	e.addNode("n1", true, nil)
	e.addNode("n2", true, nil)
	e.addNode("n3", true, nil)
	e.reconcile("local")
	ss := e.sessions()
	if len(ss) != 1 || len(ss[0].NicTargets) != 1 || ss[0].NicTargets[0].VMExtID != "vm-n2" {
		t.Fatalf("want only n2 as target, got %+v", ss[0].NicTargets)
	}
}

func TestCategoryMode(t *testing.T) {
	s := lbService("cat", port("http", corev1.ProtocolTCP, 80, 30080))
	s.Annotations = map[string]string{AnnTargetMode: "category", AnnTargetCategory: "KubernetesClusterName=prod"}
	e := newEnv(t, s)
	e.ntnx.Categories["KubernetesClusterName=prod"] = "cat-123"
	e.reconcile("cat")
	ss := e.sessions()
	if len(ss) != 1 || len(ss[0].CategoryTargets) != 1 || ss[0].CategoryTargets[0].CategoryExtIDs[0] != "cat-123" || ss[0].CategoryTargets[0].Port != 30080 {
		t.Fatalf("category target wrong: %+v", ss)
	}
	if len(ss[0].NicTargets) != 0 {
		t.Fatal("no NIC targets expected in category mode")
	}
}

func TestDriftIsCorrected(t *testing.T) {
	e := newEnv(t, lbService("web", port("http", corev1.ProtocolTCP, 80, 30080)))
	e.addNode("n1", true, nil)
	e.reconcile("web")

	// Someone deletes the session in Prism Central: it is recreated.
	for id := range e.ntnx.Sessions {
		delete(e.ntnx.Sessions, id)
	}
	e.reconcile("web")
	if len(e.sessions()) != 1 {
		t.Fatal("deleted session should be recreated")
	}

	// Someone edits targets by hand: they are put back.
	for _, s := range e.ntnx.Sessions {
		s.NicTargets = nil
	}
	e.reconcile("web")
	if len(e.sessions()[0].NicTargets) != 1 {
		t.Fatal("edited session should be repaired")
	}
}

func TestInvalidConfigDoesNothing(t *testing.T) {
	s := lbService("bad", port("http", corev1.ProtocolTCP, 80, 30080))
	s.Annotations = map[string]string{AnnTargetMode: "bogus"}
	e := newEnv(t, s)
	e.addNode("n1", true, nil)
	e.reconcile("bad")
	if len(e.sessions()) != 0 {
		t.Fatal("no session expected for invalid config")
	}
}

func TestSessionNameBounded(t *testing.T) {
	s := lbService("a-very-long-service-name-that-goes-on-and-on-and-on-forever-and-ever", port("x", corev1.ProtocolTCP, 80, 1))
	s.Namespace = "a-namespace-that-is-also-quite-long"
	n := sessionName("cluster-with-long-name", s, s.Spec.Ports[0])
	if len(n) > maxNameLen {
		t.Fatalf("name too long: %d", len(n))
	}
	if n == sessionName("cluster-with-long-name", s, port("y", corev1.ProtocolTCP, 81, 1)) {
		t.Fatal("names must differ per port")
	}
}
