package nutanix

import (
	"context"
	"fmt"
	"sort"
	"sync"
)

// Fake is an in-memory Client for tests. Tasks finish immediately.
type Fake struct {
	mu         sync.Mutex
	Sessions   map[string]*Session
	VMs        map[string]*VM
	Categories map[string]string // "key=value" -> ext ID
	// Calls counts operations by name (create/update/delete).
	Calls  map[string]int
	nextID int
	nextIP int
	// FailTasks makes every task report failure.
	FailTasks bool
}

var _ Client = (*Fake)(nil)

// NewFake returns an empty fake.
func NewFake() *Fake {
	return &Fake{
		Sessions:   map[string]*Session{},
		VMs:        map[string]*VM{},
		Categories: map[string]string{},
		Calls:      map[string]int{},
	}
}

func (f *Fake) id(prefix string) string {
	f.nextID++
	return fmt.Sprintf("%s-%04d", prefix, f.nextID)
}

func clone(s *Session) Session {
	c := *s
	c.Ports = append([]PortRange(nil), s.Ports...)
	c.NicTargets = append([]NicTarget(nil), s.NicTargets...)
	c.CategoryTargets = nil
	for _, ct := range s.CategoryTargets {
		c.CategoryTargets = append(c.CategoryTargets, CategoryTarget{CategoryExtIDs: append([]string(nil), ct.CategoryExtIDs...), Port: ct.Port})
	}
	return c
}

func (f *Fake) ListSessions(context.Context) ([]Session, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []Session
	for _, s := range f.Sessions {
		out = append(out, clone(s))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

func (f *Fake) GetSession(_ context.Context, id string) (*Session, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	s, ok := f.Sessions[id]
	if !ok {
		return nil, ErrNotFound
	}
	c := clone(s)
	return &c, nil
}

func (f *Fake) allocate(s *Session, prev *Session) {
	if s.VIP.Static {
		return
	}
	if prev != nil && prev.VIP.IP != "" && prev.VIP.SubnetExtID == s.VIP.SubnetExtID {
		s.VIP.IP = prev.VIP.IP
		return
	}
	f.nextIP++
	s.VIP.IP = fmt.Sprintf("10.0.0.%d", 100+f.nextIP)
}

func (f *Fake) CreateSession(_ context.Context, s *Session) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.Calls["create"]++
	c := clone(s)
	c.ExtID = f.id("lb")
	f.allocate(&c, nil)
	f.Sessions[c.ExtID] = &c
	return f.id("task"), nil
}

func (f *Fake) UpdateSession(_ context.Context, s *Session) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.Calls["update"]++
	prev, ok := f.Sessions[s.ExtID]
	if !ok {
		return "", ErrNotFound
	}
	c := clone(s)
	f.allocate(&c, prev)
	f.Sessions[c.ExtID] = &c
	return f.id("task"), nil
}

func (f *Fake) DeleteSession(_ context.Context, id string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.Calls["delete"]++
	if _, ok := f.Sessions[id]; !ok {
		return "", ErrNotFound
	}
	delete(f.Sessions, id)
	return f.id("task"), nil
}

func (f *Fake) TaskStatus(_ context.Context, id string) (bool, []string, error) {
	if f.FailTasks {
		return true, nil, fmt.Errorf("task %s failed", id)
	}
	return true, nil, nil
}

func (f *Fake) GetVM(_ context.Context, id string) (*VM, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	vm, ok := f.VMs[id]
	if !ok {
		return nil, ErrNotFound
	}
	return vm, nil
}

func (f *Fake) FindVMByName(_ context.Context, name string) (*VM, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, vm := range f.VMs {
		if vm.Name == name {
			return vm, nil
		}
	}
	return nil, ErrNotFound
}

func (f *Fake) ResolveCategory(_ context.Context, k, v string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	id, ok := f.Categories[k+"="+v]
	if !ok {
		return "", ErrNotFound
	}
	return id, nil
}
