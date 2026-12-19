// Package nutanix wraps the Nutanix Prism Central v4 APIs that the operator
// needs: Flow Virtual Networking load balancer sessions, VM NIC lookups,
// category lookups and task polling.
package nutanix

import (
	"context"
	"errors"
)

// Protocol is the L4 protocol a load balancer session listens on.
type Protocol string

const (
	ProtocolTCP Protocol = "TCP"
	ProtocolUDP Protocol = "UDP"
)

// PortRange is an inclusive listener port range.
type PortRange struct {
	Start int
	End   int
}

// VIP describes the virtual IP of a load balancer session.
type VIP struct {
	// SubnetExtID is the subnet the VIP is allocated from.
	SubnetExtID string
	// IP is the requested (Static) or allocated (Dynamic) address.
	IP string
	// Static is true when IP was requested explicitly.
	Static bool
}

// NicTarget is a single backend: a VM NIC and the port traffic is sent to.
type NicTarget struct {
	VMExtID  string
	NicExtID string
	Port     int
	// Health is reported by Nutanix (HEALTHY / UNHEALTHY / ""); read only.
	Health string
}

// CategoryTarget selects backends by Nutanix category; every VM NIC
// carrying all listed categories becomes a backend.
type CategoryTarget struct {
	CategoryExtIDs []string
	Port           int
}

// HealthCheck configures backend health probes. Zero values mean "use the
// Nutanix default".
type HealthCheck struct {
	IntervalSecs     int
	TimeoutSecs      int
	SuccessThreshold int
	FailureThreshold int
}

// Session is the operator's view of a Flow load balancer session.
type Session struct {
	ExtID           string
	Name            string
	Description     string
	VPCExtID        string
	Protocol        Protocol
	Ports           []PortRange
	VIP             VIP
	NicTargets      []NicTarget
	CategoryTargets []CategoryTarget
	HealthCheck     HealthCheck
}

// NIC is a VM network interface.
type NIC struct {
	ExtID       string
	SubnetExtID string
	IPs         []string
}

// VM is the subset of a Nutanix VM the operator cares about.
type VM struct {
	ExtID string
	Name  string
	NICs  []NIC
}

// ErrNotFound is returned when an entity does not exist.
var ErrNotFound = errors.New("not found")

// Client is the set of Nutanix operations the controller uses. It is an
// interface so the controller can be unit tested with a fake.
type Client interface {
	// ListSessions returns every load balancer session visible to the user.
	ListSessions(ctx context.Context) ([]Session, error)
	// GetSession returns one session or ErrNotFound.
	GetSession(ctx context.Context, extID string) (*Session, error)
	// CreateSession starts creation and returns the Prism task ID.
	CreateSession(ctx context.Context, s *Session) (taskID string, err error)
	// UpdateSession replaces the mutable spec of an existing session and
	// returns the Prism task ID.
	UpdateSession(ctx context.Context, s *Session) (taskID string, err error)
	// DeleteSession starts deletion and returns the Prism task ID. Deleting a
	// session that does not exist returns ErrNotFound.
	DeleteSession(ctx context.Context, extID string) (taskID string, err error)
	// TaskStatus reports whether a task is done, the entity IDs it touched,
	// and an error if the task failed.
	TaskStatus(ctx context.Context, taskID string) (done bool, entities []string, err error)
	// GetVM returns a VM with its NICs, or ErrNotFound.
	GetVM(ctx context.Context, extID string) (*VM, error)
	// FindVMByName returns the single VM with this exact name, or ErrNotFound.
	FindVMByName(ctx context.Context, name string) (*VM, error)
	// ResolveCategory maps key=value to a category ext ID, or ErrNotFound.
	ResolveCategory(ctx context.Context, key, value string) (string, error)
}
