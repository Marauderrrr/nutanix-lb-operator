package nutanix

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	netcfg "github.com/nutanix/ntnx-api-golang-clients/networking-go-client/v4/models/networking/v4/config"
)

func TestSDKRoundTrip(t *testing.T) {
	in := Session{
		Name:        "k8s-test-default-web-tcp-80",
		Description: "managed-by=nutanix-lb-operator;uid=x",
		VPCExtID:    "vpc",
		Protocol:    ProtocolUDP,
		Ports:       []PortRange{{Start: 53, End: 53}},
		VIP:         VIP{SubnetExtID: "sub", IP: "10.0.0.5", Static: true},
		NicTargets:  []NicTarget{{VMExtID: "vm1", NicExtID: "nic1", Port: 30053}},
		HealthCheck: HealthCheck{IntervalSecs: 5, TimeoutSecs: 2, SuccessThreshold: 2, FailureThreshold: 3},
	}
	raw := netcfg.NewLoadBalancerSession()
	applyToSDK(&in, raw)
	out := fromSDK(raw)
	if !reflect.DeepEqual(in, out) {
		t.Fatalf("round trip mismatch:\n in=%+v\nout=%+v", in, out)
	}

	b, err := json.Marshal(raw)
	if err != nil {
		t.Fatal(err)
	}
	js := string(b)
	for _, want := range []string{`"vpcReference":"vpc"`, `"protocol":"UDP"`, `"assignmentType":"STATIC"`, `"virtualNicReference":"nic1"`, `"startPort":53`, `"type":"NETWORK_LOAD_BALANCER"`} {
		if !strings.Contains(js, want) {
			t.Errorf("JSON missing %s: %s", want, js)
		}
	}
}

func TestDynamicVIPKeepsAllocatedAddress(t *testing.T) {
	raw := netcfg.NewLoadBalancerSession()
	applyToSDK(&Session{VIP: VIP{SubnetExtID: "sub", IP: "10.0.0.7", Static: true}}, raw)
	// Switching the same subnet to dynamic keeps the address it already has.
	applyToSDK(&Session{VIP: VIP{SubnetExtID: "sub"}}, raw)
	got := fromSDK(raw)
	if got.VIP.Static || got.VIP.IP != "10.0.0.7" {
		t.Fatalf("got %+v", got.VIP)
	}
}

func TestCategoryTargetsJSON(t *testing.T) {
	raw := netcfg.NewLoadBalancerSession()
	applyToSDK(&Session{CategoryTargets: []CategoryTarget{{CategoryExtIDs: []string{"c1"}, Port: 30080}}}, raw)
	b, _ := json.Marshal(raw.TargetsConfig)
	if !strings.Contains(string(b), `"matchAll":[{`) || !strings.Contains(string(b), `"scope":"VM"`) {
		t.Fatalf("unexpected JSON: %s", b)
	}
}

func TestVMFromAnyReadsNICs(t *testing.T) {
	v := map[string]any{
		"extId": "vm1", "name": "node-1",
		"nics": []any{
			map[string]any{"extId": "n1", "networkInfo": map[string]any{
				"subnet":     map[string]any{"extId": "s1"},
				"ipv4Config": map[string]any{"ipAddress": map[string]any{"value": "10.1.1.1"}},
			}},
			map[string]any{"extId": "n2", "nicNetworkInfo": map[string]any{
				"subnet":   map[string]any{"extId": "s2"},
				"ipv4Info": map[string]any{"learnedIpAddresses": []any{map[string]any{"value": "10.2.2.2"}}},
			}},
		},
	}
	vm, err := vmFromAny(v)
	if err != nil {
		t.Fatal(err)
	}
	want := []NIC{{ExtID: "n1", SubnetExtID: "s1", IPs: []string{"10.1.1.1"}}, {ExtID: "n2", SubnetExtID: "s2", IPs: []string{"10.2.2.2"}}}
	if !reflect.DeepEqual(vm.NICs, want) {
		t.Fatalf("got %+v", vm.NICs)
	}
}
