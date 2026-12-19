package nutanix

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	netapi "github.com/nutanix/ntnx-api-golang-clients/networking-go-client/v4/api"
	netclient "github.com/nutanix/ntnx-api-golang-clients/networking-go-client/v4/client"
	netcommon "github.com/nutanix/ntnx-api-golang-clients/networking-go-client/v4/models/common/v1/config"
	netcfg "github.com/nutanix/ntnx-api-golang-clients/networking-go-client/v4/models/networking/v4/config"
	neterr "github.com/nutanix/ntnx-api-golang-clients/networking-go-client/v4/models/networking/v4/error"
	netprism "github.com/nutanix/ntnx-api-golang-clients/networking-go-client/v4/models/prism/v4/config"
	prismapi "github.com/nutanix/ntnx-api-golang-clients/prism-go-client/v4/api"
	prismclient "github.com/nutanix/ntnx-api-golang-clients/prism-go-client/v4/client"
	prismcfg "github.com/nutanix/ntnx-api-golang-clients/prism-go-client/v4/models/prism/v4/config"
	vmmapi "github.com/nutanix/ntnx-api-golang-clients/vmm-go-client/v4/api"
	vmmclient "github.com/nutanix/ntnx-api-golang-clients/vmm-go-client/v4/client"
)

// Config holds Prism Central connection settings.
type Config struct {
	Host     string // hostname or IP, no scheme
	Port     int    // default 9440
	Username string
	Password string
	Insecure bool   // skip TLS verification
	CACert   []byte // optional extra CA bundle (PEM)
}

// SDKClient implements Client on top of the official Nutanix v4 Go SDKs.
type SDKClient struct {
	lb    *netapi.LoadBalancerSessionsApi
	vms   *vmmapi.VmApi
	tasks *prismapi.TasksApi
	cats  *prismapi.CategoriesApi
}

var _ Client = (*SDKClient)(nil)

// NewSDKClient builds a client for the given Prism Central.
func NewSDKClient(cfg Config) (*SDKClient, error) {
	if cfg.Host == "" || cfg.Username == "" || cfg.Password == "" {
		return nil, errors.New("prism central host, username and password are required")
	}
	if cfg.Port == 0 {
		cfg.Port = 9440
	}

	nc := netclient.NewApiClient()
	nc.Host, nc.Port, nc.Username, nc.Password = cfg.Host, cfg.Port, cfg.Username, cfg.Password
	nc.SetVerifySSL(!cfg.Insecure)

	vc := vmmclient.NewApiClient()
	vc.Host, vc.Port, vc.Username, vc.Password = cfg.Host, cfg.Port, cfg.Username, cfg.Password
	vc.SetVerifySSL(!cfg.Insecure)

	pc := prismclient.NewApiClient()
	pc.Host, pc.Port, pc.Username, pc.Password = cfg.Host, cfg.Port, cfg.Username, cfg.Password
	pc.SetVerifySSL(!cfg.Insecure)

	if len(cfg.CACert) > 0 {
		for _, f := range []func([]byte) error{nc.SetAdditionalCACertificates, vc.SetAdditionalCACertificates, pc.SetAdditionalCACertificates} {
			if err := f(cfg.CACert); err != nil {
				return nil, fmt.Errorf("loading CA certificate: %w", err)
			}
		}
	}

	return &SDKClient{
		lb:    netapi.NewLoadBalancerSessionsApi(nc),
		vms:   vmmapi.NewVmApi(vc),
		tasks: prismapi.NewTasksApi(pc),
		cats:  prismapi.NewCategoriesApi(pc),
	}, nil
}

// isNotFound reports whether an SDK error is an HTTP 404.
func isNotFound(err error) bool {
	if err == nil {
		return false
	}
	var e1 netclient.GenericOpenAPIError
	if errors.As(err, &e1) && strings.HasPrefix(e1.Status, "404") {
		return true
	}
	var e2 vmmclient.GenericOpenAPIError
	if errors.As(err, &e2) && strings.HasPrefix(e2.Status, "404") {
		return true
	}
	var e3 prismclient.GenericOpenAPIError
	if errors.As(err, &e3) && strings.HasPrefix(e3.Status, "404") {
		return true
	}
	return strings.Contains(err.Error(), "404 Not Found")
}

func ptr[T any](v T) *T { return &v }

func deref[T any](p *T) T {
	var zero T
	if p == nil {
		return zero
	}
	return *p
}

// ---- load balancer sessions ----

const pageSize = 100

func (c *SDKClient) ListSessions(_ context.Context) ([]Session, error) {
	var out []Session
	for page := 0; ; page++ {
		resp, err := c.lb.ListLoadBalancerSessions(ptr(page), ptr(pageSize), nil, nil, nil)
		if err != nil {
			return nil, fmt.Errorf("listing load balancer sessions: %w", err)
		}
		if resp == nil || resp.Data == nil {
			return out, nil
		}
		items, ok := resp.Data.GetValue().([]netcfg.LoadBalancerSession)
		if !ok {
			if e, isErr := resp.Data.GetValue().(neterr.ErrorResponse); isErr {
				return nil, fmt.Errorf("listing load balancer sessions: %v", e)
			}
			return out, nil
		}
		for i := range items {
			out = append(out, fromSDK(&items[i]))
		}
		if len(items) < pageSize {
			return out, nil
		}
	}
}

func (c *SDKClient) getRaw(extID string) (*netcfg.LoadBalancerSession, error) {
	resp, err := c.lb.GetLoadBalancerSessionById(ptr(extID), nil)
	if err != nil {
		if isNotFound(err) {
			return nil, ErrNotFound
		}
		return nil, fmt.Errorf("getting load balancer session %s: %w", extID, err)
	}
	if resp == nil || resp.Data == nil {
		return nil, ErrNotFound
	}
	s, ok := resp.Data.GetValue().(netcfg.LoadBalancerSession)
	if !ok {
		return nil, fmt.Errorf("getting load balancer session %s: unexpected response %T", extID, resp.Data.GetValue())
	}
	return &s, nil
}

func (c *SDKClient) GetSession(_ context.Context, extID string) (*Session, error) {
	raw, err := c.getRaw(extID)
	if err != nil {
		return nil, err
	}
	s := fromSDK(raw)
	return &s, nil
}

func (c *SDKClient) CreateSession(_ context.Context, s *Session) (string, error) {
	body := netcfg.NewLoadBalancerSession()
	applyToSDK(s, body)
	resp, err := c.lb.CreateLoadBalancerSession(body)
	if err != nil {
		return "", fmt.Errorf("creating load balancer session %s: %w", s.Name, err)
	}
	return taskID(resp)
}

func (c *SDKClient) UpdateSession(_ context.Context, s *Session) (string, error) {
	// Fetch the current object so the SDK can send its ETag (If-Match) and
	// so fields the operator does not manage are preserved.
	raw, err := c.getRaw(s.ExtID)
	if err != nil {
		return "", err
	}
	applyToSDK(s, raw)
	resp, err := c.lb.UpdateLoadBalancerSessionById(ptr(s.ExtID), raw)
	if err != nil {
		return "", fmt.Errorf("updating load balancer session %s: %w", s.Name, err)
	}
	return taskID(resp)
}

func (c *SDKClient) DeleteSession(_ context.Context, extID string) (string, error) {
	resp, err := c.lb.DeleteLoadBalancerSessionById(ptr(extID))
	if err != nil {
		if isNotFound(err) {
			return "", ErrNotFound
		}
		return "", fmt.Errorf("deleting load balancer session %s: %w", extID, err)
	}
	return taskID(resp)
}

func taskID(resp *netcfg.TaskReferenceApiResponse) (string, error) {
	if resp == nil || resp.Data == nil {
		return "", errors.New("empty task response")
	}
	switch v := resp.Data.GetValue().(type) {
	case netprism.TaskReference:
		return deref(v.ExtId), nil
	case neterr.ErrorResponse:
		return "", fmt.Errorf("api error: %+v", v)
	default:
		return "", fmt.Errorf("unexpected task response %T", v)
	}
}

// fromSDK converts an SDK session to the operator's model.
func fromSDK(r *netcfg.LoadBalancerSession) Session {
	s := Session{
		ExtID:       deref(r.ExtId),
		Name:        deref(r.Name),
		Description: deref(r.Description),
		VPCExtID:    deref(r.VpcReference),
	}
	if l := r.Listener; l != nil {
		if l.Protocol != nil {
			switch *l.Protocol {
			case netcfg.PROTOCOL_TCP:
				s.Protocol = ProtocolTCP
			case netcfg.PROTOCOL_UDP:
				s.Protocol = ProtocolUDP
			}
		}
		for _, pr := range l.PortRanges {
			s.Ports = append(s.Ports, PortRange{Start: deref(pr.StartPort), End: deref(pr.EndPort)})
		}
		if v := l.VirtualIP; v != nil {
			s.VIP.SubnetExtID = deref(v.SubnetReference)
			s.VIP.Static = v.AssignmentType != nil && *v.AssignmentType == netcfg.ASSIGNMENTTYPE_STATIC
			if v.IpAddress != nil && v.IpAddress.Ipv4 != nil {
				s.VIP.IP = deref(v.IpAddress.Ipv4.Value)
			}
		}
	}
	if t := r.TargetsConfig; t != nil {
		for _, n := range t.NicTargets {
			nt := NicTarget{VMExtID: deref(n.VmReference), NicExtID: deref(n.VirtualNicReference), Port: deref(n.Port)}
			if n.Health != nil {
				nt.Health = n.Health.GetName()
			}
			s.NicTargets = append(s.NicTargets, nt)
		}
		for _, ct := range t.CategoryTargets {
			c := CategoryTarget{Port: deref(ct.Port)}
			for _, sel := range ct.MatchAll {
				c.CategoryExtIDs = append(c.CategoryExtIDs, deref(sel.ExtId))
			}
			s.CategoryTargets = append(s.CategoryTargets, c)
		}
	}
	if h := r.HealthCheckConfig; h != nil {
		s.HealthCheck = HealthCheck{
			IntervalSecs:     deref(h.IntervalSecs),
			TimeoutSecs:      deref(h.TimeoutSecs),
			SuccessThreshold: deref(h.SuccessThreshold),
			FailureThreshold: deref(h.FailureThreshold),
		}
	}
	return s
}

// applyToSDK writes the operator-managed fields of s into r.
func applyToSDK(s *Session, r *netcfg.LoadBalancerSession) {
	r.Name = ptr(s.Name)
	r.Description = ptr(s.Description)
	r.VpcReference = ptr(s.VPCExtID)
	r.Type = netcfg.LOADBALANCERSESSIONTYPE_NETWORK_LOAD_BALANCER.Ref()
	r.Algorithm = netcfg.ALGORITHM_FIVE_TUPLE_HASH.Ref()

	l := netcfg.NewListener()
	switch s.Protocol {
	case ProtocolUDP:
		l.Protocol = netcfg.PROTOCOL_UDP.Ref()
	default:
		l.Protocol = netcfg.PROTOCOL_TCP.Ref()
	}
	l.PortRanges = []netcfg.PortRange{}
	for _, p := range s.Ports {
		pr := netcfg.NewPortRange()
		pr.StartPort, pr.EndPort = ptr(p.Start), ptr(p.End)
		l.PortRanges = append(l.PortRanges, *pr)
	}
	vip := netcfg.NewVirtualIP()
	vip.SubnetReference = ptr(s.VIP.SubnetExtID)
	if s.VIP.Static && s.VIP.IP != "" {
		vip.AssignmentType = netcfg.ASSIGNMENTTYPE_STATIC.Ref()
		ip := netcommon.NewIPAddress()
		v4 := netcommon.NewIPv4Address()
		v4.Value = ptr(s.VIP.IP)
		v4.PrefixLength = ptr(32)
		ip.Ipv4 = v4
		vip.IpAddress = ip
	} else {
		vip.AssignmentType = netcfg.ASSIGNMENTTYPE_DYNAMIC.Ref()
		// Keep an already-allocated dynamic address stable across updates.
		if r.Listener != nil && r.Listener.VirtualIP != nil && r.Listener.VirtualIP.IpAddress != nil &&
			deref(r.Listener.VirtualIP.SubnetReference) == s.VIP.SubnetExtID {
			vip.IpAddress = r.Listener.VirtualIP.IpAddress
		}
	}
	l.VirtualIP = vip
	r.Listener = l

	t := netcfg.NewTarget()
	for _, n := range s.NicTargets {
		nt := netcfg.NewNicTarget()
		nt.VmReference = ptr(n.VMExtID)
		nt.VirtualNicReference = ptr(n.NicExtID)
		if n.Port > 0 {
			nt.Port = ptr(n.Port)
		}
		t.NicTargets = append(t.NicTargets, *nt)
	}
	for _, c := range s.CategoryTargets {
		ct := netcfg.NewCategoryTarget()
		for _, id := range c.CategoryExtIDs {
			sel := netcfg.NewCategoryVnicSelector()
			sel.ExtId = ptr(id)
			sel.Scope = netcfg.CATEGORYSCOPE_VM.Ref()
			ct.MatchAll = append(ct.MatchAll, *sel)
		}
		if c.Port > 0 {
			ct.Port = ptr(c.Port)
		}
		t.CategoryTargets = append(t.CategoryTargets, *ct)
	}
	r.TargetsConfig = t

	h := netcfg.NewHealthCheck()
	if s.HealthCheck.IntervalSecs > 0 {
		h.IntervalSecs = ptr(s.HealthCheck.IntervalSecs)
	}
	if s.HealthCheck.TimeoutSecs > 0 {
		h.TimeoutSecs = ptr(s.HealthCheck.TimeoutSecs)
	}
	if s.HealthCheck.SuccessThreshold > 0 {
		h.SuccessThreshold = ptr(s.HealthCheck.SuccessThreshold)
	}
	if s.HealthCheck.FailureThreshold > 0 {
		h.FailureThreshold = ptr(s.HealthCheck.FailureThreshold)
	}
	r.HealthCheckConfig = h
}

// ---- tasks ----

func (c *SDKClient) TaskStatus(_ context.Context, id string) (bool, []string, error) {
	resp, err := c.tasks.GetTaskById(ptr(id), nil)
	if err != nil {
		return false, nil, fmt.Errorf("getting task %s: %w", id, err)
	}
	if resp == nil || resp.Data == nil {
		return false, nil, fmt.Errorf("getting task %s: empty response", id)
	}
	t, ok := resp.Data.GetValue().(prismcfg.Task)
	if !ok {
		return false, nil, fmt.Errorf("getting task %s: unexpected response %T", id, resp.Data.GetValue())
	}
	var ents []string
	for _, e := range t.EntitiesAffected {
		if e.ExtId != nil {
			ents = append(ents, *e.ExtId)
		}
	}
	if t.Status == nil {
		return false, ents, nil
	}
	switch *t.Status {
	case prismcfg.TASKSTATUS_SUCCEEDED:
		return true, ents, nil
	case prismcfg.TASKSTATUS_FAILED, prismcfg.TASKSTATUS_CANCELED:
		msg := deref(t.LegacyErrorMessage)
		for _, m := range t.ErrorMessages {
			if m.Message != nil {
				msg = strings.TrimSpace(msg + " " + *m.Message)
			}
		}
		return true, ents, fmt.Errorf("task %s %s: %s", id, t.Status.GetName(), msg)
	default:
		return false, ents, nil
	}
}

// ---- VMs ----

// sdkNic is decoded from the SDK's JSON so we do not depend on the
// version-specific oneOf wrappers for NIC network info.
type sdkNic struct {
	ExtID       string `json:"extId"`
	NetworkInfo *struct {
		Subnet *struct {
			ExtID string `json:"extId"`
		} `json:"subnet"`
		Ipv4Config *struct {
			IPAddress *struct {
				Value string `json:"value"`
			} `json:"ipAddress"`
		} `json:"ipv4Config"`
		Ipv4Info *struct {
			LearnedIPAddresses []struct {
				Value string `json:"value"`
			} `json:"learnedIpAddresses"`
		} `json:"ipv4Info"`
	} `json:"networkInfo"`
	NicNetworkInfo json.RawMessage `json:"nicNetworkInfo"`
}

type sdkVM struct {
	ExtID string   `json:"extId"`
	Name  string   `json:"name"`
	Nics  []sdkNic `json:"nics"`
}

func vmFromAny(v any) (*VM, error) {
	b, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	var raw sdkVM
	if err := json.Unmarshal(b, &raw); err != nil {
		return nil, err
	}
	vm := &VM{ExtID: raw.ExtID, Name: raw.Name}
	for _, n := range raw.Nics {
		ni := n.NetworkInfo
		if ni == nil && len(n.NicNetworkInfo) > 0 {
			// Newer API versions move network info under nicNetworkInfo.
			_ = json.Unmarshal(n.NicNetworkInfo, &ni)
		}
		nic := NIC{ExtID: n.ExtID}
		if ni != nil {
			if ni.Subnet != nil {
				nic.SubnetExtID = ni.Subnet.ExtID
			}
			if ni.Ipv4Config != nil && ni.Ipv4Config.IPAddress != nil && ni.Ipv4Config.IPAddress.Value != "" {
				nic.IPs = append(nic.IPs, ni.Ipv4Config.IPAddress.Value)
			}
			if ni.Ipv4Info != nil {
				for _, l := range ni.Ipv4Info.LearnedIPAddresses {
					nic.IPs = append(nic.IPs, l.Value)
				}
			}
		}
		vm.NICs = append(vm.NICs, nic)
	}
	return vm, nil
}

func (c *SDKClient) GetVM(_ context.Context, extID string) (*VM, error) {
	resp, err := c.vms.GetVmById(ptr(extID))
	if err != nil {
		if isNotFound(err) {
			return nil, ErrNotFound
		}
		return nil, fmt.Errorf("getting VM %s: %w", extID, err)
	}
	if resp == nil || resp.Data == nil {
		return nil, ErrNotFound
	}
	return vmFromAny(resp.Data.GetValue())
}

func (c *SDKClient) FindVMByName(_ context.Context, name string) (*VM, error) {
	filter := fmt.Sprintf("name eq '%s'", strings.ReplaceAll(name, "'", "''"))
	resp, err := c.vms.ListVms(ptr(0), ptr(2), &filter, nil, nil)
	if err != nil {
		return nil, fmt.Errorf("listing VMs named %q: %w", name, err)
	}
	if resp == nil || resp.Data == nil {
		return nil, ErrNotFound
	}
	b, err := json.Marshal(resp.Data.GetValue())
	if err != nil {
		return nil, err
	}
	var list []json.RawMessage
	if err := json.Unmarshal(b, &list); err != nil || len(list) == 0 {
		return nil, ErrNotFound
	}
	if len(list) > 1 {
		return nil, fmt.Errorf("more than one VM is named %q", name)
	}
	var v any
	_ = json.Unmarshal(list[0], &v)
	vm, err := vmFromAny(v)
	if err != nil {
		return nil, err
	}
	// List responses may omit NICs; fetch the full VM.
	if len(vm.NICs) == 0 && vm.ExtID != "" {
		return c.GetVM(context.Background(), vm.ExtID)
	}
	return vm, nil
}

// ---- categories ----

func (c *SDKClient) ResolveCategory(_ context.Context, key, value string) (string, error) {
	esc := func(s string) string { return strings.ReplaceAll(s, "'", "''") }
	filter := fmt.Sprintf("key eq '%s' and value eq '%s'", esc(key), esc(value))
	resp, err := c.cats.ListCategories(ptr(0), ptr(1), &filter, nil, nil, nil, nil)
	if err != nil {
		return "", fmt.Errorf("looking up category %s=%s: %w", key, value, err)
	}
	if resp == nil || resp.Data == nil {
		return "", ErrNotFound
	}
	cats, ok := resp.Data.GetValue().([]prismcfg.Category)
	if !ok || len(cats) == 0 || cats[0].ExtId == nil {
		return "", ErrNotFound
	}
	return *cats[0].ExtId, nil
}
