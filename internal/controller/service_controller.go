// Package controller reconciles Kubernetes Services of type LoadBalancer into
// Nutanix Flow Virtual Networking load balancer sessions.
package controller

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/Marauderrrr/nutanix-lb-operator/internal/nutanix"
)

const (
	taskPollInterval = 3 * time.Second
	retryInterval    = 30 * time.Second
)

// ServiceReconciler keeps Nutanix load balancer sessions in sync with
// Services: it creates, updates and deletes sessions and writes the VIP to
// the Service status.
type ServiceReconciler struct {
	client.Client
	Nutanix  nutanix.Client
	Recorder record.EventRecorder
	Opts     Options

	vms *vmCache

	mu      sync.Mutex
	pending map[types.UID][]pendingTask
}

type pendingTask struct {
	ID      string
	Op      string // create / update / delete
	Session string
}

// +kubebuilder:rbac:groups="",resources=services,verbs=get;list;watch;update;patch
// +kubebuilder:rbac:groups="",resources=services/status,verbs=get;update;patch
// +kubebuilder:rbac:groups="",resources=nodes,verbs=get;list;watch
// +kubebuilder:rbac:groups=discovery.k8s.io,resources=endpointslices,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=events,verbs=create;patch

func (r *ServiceReconciler) init() {
	if r.vms == nil {
		r.vms = newVMCache()
	}
	if r.pending == nil {
		r.pending = map[types.UID][]pendingTask{}
	}
}

func (r *ServiceReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	r.mu.Lock()
	r.init()
	r.mu.Unlock()
	logger := log.FromContext(ctx)

	svc := &corev1.Service{}
	if err := r.Get(ctx, req.NamespacedName, svc); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	// Never act while an earlier Nutanix task for this Service is running:
	// it keeps creates idempotent without any external state.
	if wait, err := r.checkTasks(ctx, svc); err != nil {
		return ctrl.Result{}, err
	} else if wait {
		return ctrl.Result{RequeueAfter: taskPollInterval}, nil
	}

	if !svc.DeletionTimestamp.IsZero() || !r.Opts.manages(svc) {
		return r.cleanup(ctx, svc)
	}

	if !controllerutil.ContainsFinalizer(svc, Finalizer) {
		patch := client.MergeFrom(svc.DeepCopy())
		controllerutil.AddFinalizer(svc, Finalizer)
		if err := r.Patch(ctx, svc, patch); err != nil {
			return ctrl.Result{}, err
		}
	}

	cfg, err := r.Opts.resolveConfig(svc)
	if err != nil {
		r.Recorder.Event(svc, corev1.EventTypeWarning, "InvalidConfig", err.Error())
		return ctrl.Result{}, nil // wait for the Service to be edited
	}

	ports, unsupported := supportedPorts(svc)
	for _, p := range unsupported {
		r.Recorder.Eventf(svc, corev1.EventTypeWarning, "UnsupportedProtocol",
			"port %d/%s is ignored: Flow load balancers support TCP and UDP only", p.Port, p.Protocol)
	}
	for _, p := range ports {
		if p.NodePort == 0 {
			r.Recorder.Event(svc, corev1.EventTypeWarning, "NoNodePort",
				"Service has no node ports; set spec.allocateLoadBalancerNodePorts to true")
			return ctrl.Result{}, nil
		}
	}

	owned, err := r.ownedSessions(ctx, svc)
	if err != nil {
		return ctrl.Result{}, err
	}

	b, skipped, err := r.resolveBackends(ctx, svc, cfg)
	if err != nil {
		r.Recorder.Event(svc, corev1.EventTypeWarning, "BackendsFailed", err.Error())
		return ctrl.Result{RequeueAfter: retryInterval}, nil
	}
	if len(skipped) > 0 {
		r.Recorder.Eventf(svc, corev1.EventTypeWarning, "NodesSkipped", "some nodes could not be added as targets: %s", strings.Join(skipped, "; "))
	}
	if cfg.TargetMode == TargetModeNICs && len(b.nics) == 0 {
		r.Recorder.Event(svc, corev1.EventTypeWarning, "NoBackends", "no eligible nodes could be mapped to Nutanix VM NICs; leaving load balancer unchanged")
		return ctrl.Result{RequeueAfter: retryInterval}, nil
	}

	var tasks []pendingTask
	wanted := map[string]bool{}
	current := map[string]*nutanix.Session{} // port key -> live session

	// Pick the shared VIP: an explicit one, or the address of the session
	// that got a dynamic VIP first (the "anchor").
	sharedIP, anchorKey := cfg.StaticVIP, ""
	if sharedIP == "" && cfg.SharedVIP {
		for _, p := range ports {
			for _, s := range owned[portKey(p)] {
				if !s.VIP.Static && s.VIP.IP != "" && anchorKey == "" {
					sharedIP, anchorKey = s.VIP.IP, portKey(p)
				}
			}
		}
		if anchorKey == "" { // no dynamic anchor left; reuse any live address
			for _, p := range ports {
				for _, s := range owned[portKey(p)] {
					if s.VIP.IP != "" && sharedIP == "" {
						sharedIP = s.VIP.IP
					}
				}
			}
		}
	}

	waitingForVIP := false
	for i, p := range ports {
		key := portKey(p)
		wanted[key] = true
		list := owned[key]
		var have *nutanix.Session
		if len(list) > 0 {
			have = &list[0]
			for _, dup := range list[1:] { // duplicates should not exist; remove them
				t, err := r.deleteSession(ctx, &dup)
				if err != nil {
					return ctrl.Result{}, err
				}
				tasks = append(tasks, t...)
			}
		}

		vip := ""
		switch {
		case cfg.StaticVIP != "":
			vip = cfg.StaticVIP
		case !cfg.SharedVIP:
			vip = ""
		case key == anchorKey:
			vip = "" // the anchor keeps its dynamic address
		case sharedIP != "":
			vip = sharedIP
		case i == 0 && have == nil && !waitingForVIP:
			vip = "" // first port gets a dynamic VIP; the others follow it
		default:
			waitingForVIP = true
			continue
		}

		want := desiredSession(&r.Opts, cfg, svc, p, b, vip)
		switch {
		case have == nil:
			logger.Info("creating load balancer session", "session", want.Name)
			id, err := r.Nutanix.CreateSession(ctx, want)
			if err != nil {
				r.Recorder.Eventf(svc, corev1.EventTypeWarning, "CreateFailed", "creating %s: %v", want.Name, err)
				return ctrl.Result{}, err
			}
			r.Recorder.Eventf(svc, corev1.EventTypeNormal, "Creating", "creating Nutanix load balancer session %s", want.Name)
			tasks = append(tasks, pendingTask{ID: id, Op: "create", Session: want.Name})
			if cfg.SharedVIP && vip == "" {
				waitingForVIP = true // others need this session's address
			}
		case needsRecreate(want, have):
			logger.Info("recreating load balancer session", "session", want.Name)
			t, err := r.deleteSession(ctx, have)
			if err != nil {
				return ctrl.Result{}, err
			}
			tasks = append(tasks, t...)
		case needsUpdate(want, have):
			logger.Info("updating load balancer session", "session", want.Name)
			want.ExtID = have.ExtID
			id, err := r.Nutanix.UpdateSession(ctx, want)
			if err != nil {
				r.Recorder.Eventf(svc, corev1.EventTypeWarning, "UpdateFailed", "updating %s: %v", want.Name, err)
				return ctrl.Result{}, err
			}
			r.Recorder.Eventf(svc, corev1.EventTypeNormal, "Updating", "updating Nutanix load balancer session %s", want.Name)
			tasks = append(tasks, pendingTask{ID: id, Op: "update", Session: want.Name})
			current[key] = have
		default:
			current[key] = have
		}
	}

	// Remove sessions for ports that were removed from the Service.
	for key, list := range owned {
		if wanted[key] {
			continue
		}
		for i := range list {
			t, err := r.deleteSession(ctx, &list[i])
			if err != nil {
				return ctrl.Result{}, err
			}
			tasks = append(tasks, t...)
		}
	}

	if err := r.updateStatus(ctx, svc, ports, current); err != nil {
		return ctrl.Result{}, err
	}

	if len(tasks) > 0 {
		r.addTasks(svc.UID, tasks)
		return ctrl.Result{RequeueAfter: taskPollInterval}, nil
	}
	if waitingForVIP {
		return ctrl.Result{RequeueAfter: taskPollInterval}, nil
	}
	return ctrl.Result{}, nil
}

// cleanup deletes every session the Service owns and drops the finalizer.
func (r *ServiceReconciler) cleanup(ctx context.Context, svc *corev1.Service) (ctrl.Result, error) {
	if !controllerutil.ContainsFinalizer(svc, Finalizer) {
		return ctrl.Result{}, nil
	}
	owned, err := r.ownedSessions(ctx, svc)
	if err != nil {
		return ctrl.Result{}, err
	}
	var tasks []pendingTask
	for _, list := range owned {
		for i := range list {
			t, err := r.deleteSession(ctx, &list[i])
			if err != nil {
				return ctrl.Result{}, err
			}
			tasks = append(tasks, t...)
		}
	}
	if len(tasks) > 0 {
		r.addTasks(svc.UID, tasks)
		return ctrl.Result{RequeueAfter: taskPollInterval}, nil
	}

	// The Service still exists but is no longer ours: clear the VIP we set.
	if svc.DeletionTimestamp.IsZero() && len(svc.Status.LoadBalancer.Ingress) > 0 {
		patch := client.MergeFrom(svc.DeepCopy())
		svc.Status.LoadBalancer = corev1.LoadBalancerStatus{}
		if err := r.Status().Patch(ctx, svc, patch); err != nil {
			return ctrl.Result{}, err
		}
	}
	patch := client.MergeFrom(svc.DeepCopy())
	controllerutil.RemoveFinalizer(svc, Finalizer)
	if err := r.Patch(ctx, svc, patch); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	r.Recorder.Event(svc, corev1.EventTypeNormal, "Deleted", "Nutanix load balancer sessions removed")
	return ctrl.Result{}, nil
}

func (r *ServiceReconciler) deleteSession(ctx context.Context, s *nutanix.Session) ([]pendingTask, error) {
	log.FromContext(ctx).Info("deleting load balancer session", "session", s.Name, "extId", s.ExtID)
	id, err := r.Nutanix.DeleteSession(ctx, s.ExtID)
	if errors.Is(err, nutanix.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return []pendingTask{{ID: id, Op: "delete", Session: s.Name}}, nil
}

// ownedSessions returns this Service's sessions grouped by port key.
func (r *ServiceReconciler) ownedSessions(ctx context.Context, svc *corev1.Service) (map[string][]nutanix.Session, error) {
	all, err := r.Nutanix.ListSessions(ctx)
	if err != nil {
		return nil, err
	}
	out := map[string][]nutanix.Session{}
	for _, s := range all {
		m, ok := parseMeta(s.Description)
		if !ok || m.Cluster != r.Opts.ClusterName || m.UID != string(svc.UID) {
			continue
		}
		out[m.PortKey] = append(out[m.PortKey], s)
	}
	return out, nil
}

func (r *ServiceReconciler) addTasks(uid types.UID, t []pendingTask) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.pending[uid] = append(r.pending[uid], t...)
}

// checkTasks polls outstanding tasks; it returns true while any still runs.
func (r *ServiceReconciler) checkTasks(ctx context.Context, svc *corev1.Service) (bool, error) {
	r.mu.Lock()
	tasks := r.pending[svc.UID]
	r.mu.Unlock()
	if len(tasks) == 0 {
		return false, nil
	}
	var still []pendingTask
	for _, t := range tasks {
		if t.ID == "" {
			continue
		}
		done, _, err := r.Nutanix.TaskStatus(ctx, t.ID)
		switch {
		case !done && err == nil:
			still = append(still, t)
		case err != nil && !done:
			// Could not read the task (e.g. PC unreachable): keep it and retry.
			log.FromContext(ctx).Error(err, "polling task", "task", t.ID)
			still = append(still, t)
		case err != nil:
			r.Recorder.Eventf(svc, corev1.EventTypeWarning, "TaskFailed", "%s %s: %v", t.Op, t.Session, err)
		default:
			r.Recorder.Eventf(svc, corev1.EventTypeNormal, "TaskSucceeded", "%s %s done", t.Op, t.Session)
		}
	}
	r.mu.Lock()
	if len(still) == 0 {
		delete(r.pending, svc.UID)
	} else {
		r.pending[svc.UID] = still
	}
	r.mu.Unlock()
	return len(still) > 0, nil
}

// updateStatus writes the VIP(s) to status.loadBalancer.ingress.
func (r *ServiceReconciler) updateStatus(ctx context.Context, svc *corev1.Service, ports []corev1.ServicePort, current map[string]*nutanix.Session) error {
	var ingress []corev1.LoadBalancerIngress
	byIP := map[string]int{}
	for _, p := range ports {
		s := current[portKey(p)]
		if s == nil || s.VIP.IP == "" {
			continue
		}
		ps := corev1.PortStatus{Port: p.Port, Protocol: p.Protocol}
		if idx, ok := byIP[s.VIP.IP]; ok {
			ingress[idx].Ports = append(ingress[idx].Ports, ps)
			continue
		}
		byIP[s.VIP.IP] = len(ingress)
		ingress = append(ingress, corev1.LoadBalancerIngress{IP: s.VIP.IP, Ports: []corev1.PortStatus{ps}})
	}
	// Ports are only listed when the Service has more than one VIP.
	if len(ingress) == 1 {
		ingress[0].Ports = nil
	}
	if reflect.DeepEqual(ingress, svc.Status.LoadBalancer.Ingress) ||
		(len(ingress) == 0 && len(svc.Status.LoadBalancer.Ingress) == 0) {
		return nil
	}
	patch := client.MergeFrom(svc.DeepCopy())
	svc.Status.LoadBalancer.Ingress = ingress
	if err := r.Status().Patch(ctx, svc, patch); err != nil {
		return err
	}
	if len(ingress) > 0 {
		ips := make([]string, 0, len(ingress))
		for _, i := range ingress {
			ips = append(ips, i.IP)
		}
		r.Recorder.Eventf(svc, corev1.EventTypeNormal, "VIPAssigned", "load balancer address: %s", strings.Join(ips, ", "))
	}
	return nil
}

// ---- wiring ----

// SetupWithManager registers the controller and its watches.
func (r *ServiceReconciler) SetupWithManager(mgr ctrl.Manager, concurrency int) error {
	r.init()
	return ctrl.NewControllerManagedBy(mgr).
		Named("nutanix-lb").
		For(&corev1.Service{}, builder.WithPredicates(servicePredicate(r))).
		Watches(&corev1.Node{}, handler.EnqueueRequestsFromMapFunc(r.servicesForNode), builder.WithPredicates(nodePredicate())).
		Watches(&discoveryv1.EndpointSlice{}, handler.EnqueueRequestsFromMapFunc(r.serviceForSlice)).
		WithOptions(controller.Options{MaxConcurrentReconciles: concurrency}).
		Complete(r)
}

// servicePredicate ignores status-only updates and Services we never touch.
func servicePredicate(r *ServiceReconciler) predicate.Funcs {
	relevant := func(s *corev1.Service) bool {
		return r.Opts.manages(s) || controllerutil.ContainsFinalizer(s, Finalizer)
	}
	return predicate.Funcs{
		CreateFunc:  func(e event.CreateEvent) bool { s, ok := e.Object.(*corev1.Service); return ok && relevant(s) },
		DeleteFunc:  func(e event.DeleteEvent) bool { return false }, // finalizer drives cleanup
		GenericFunc: func(e event.GenericEvent) bool { s, ok := e.Object.(*corev1.Service); return ok && relevant(s) },
		UpdateFunc: func(e event.UpdateEvent) bool {
			o, ok1 := e.ObjectOld.(*corev1.Service)
			n, ok2 := e.ObjectNew.(*corev1.Service)
			if !ok1 || !ok2 || (!relevant(o) && !relevant(n)) {
				return false
			}
			return !reflect.DeepEqual(o.Spec, n.Spec) ||
				!reflect.DeepEqual(o.Annotations, n.Annotations) ||
				!reflect.DeepEqual(o.Finalizers, n.Finalizers) ||
				!o.DeletionTimestamp.Equal(n.DeletionTimestamp)
		},
	}
}

func nodePredicate() predicate.Funcs {
	return predicate.Funcs{
		UpdateFunc: func(e event.UpdateEvent) bool {
			o, ok1 := e.ObjectOld.(*corev1.Node)
			n, ok2 := e.ObjectNew.(*corev1.Node)
			if !ok1 || !ok2 {
				return false
			}
			return eligibleNode(o) != eligibleNode(n) ||
				!reflect.DeepEqual(o.Labels, n.Labels) ||
				o.Spec.ProviderID != n.Spec.ProviderID ||
				o.Annotations[AnnNodeVMUUID] != n.Annotations[AnnNodeVMUUID] ||
				!reflect.DeepEqual(o.Status.Addresses, n.Status.Addresses)
		},
	}
}

func (r *ServiceReconciler) servicesForNode(ctx context.Context, _ client.Object) []reconcile.Request {
	var list corev1.ServiceList
	if err := r.List(ctx, &list); err != nil {
		log.FromContext(ctx).Error(err, "listing services for node event")
		return nil
	}
	var out []reconcile.Request
	for i := range list.Items {
		s := &list.Items[i]
		if r.Opts.manages(s) {
			out = append(out, reconcile.Request{NamespacedName: types.NamespacedName{Namespace: s.Namespace, Name: s.Name}})
		}
	}
	return out
}

func (r *ServiceReconciler) serviceForSlice(ctx context.Context, obj client.Object) []reconcile.Request {
	name := obj.GetLabels()[discoveryv1.LabelServiceName]
	if name == "" {
		return nil
	}
	svc := &corev1.Service{}
	if err := r.Get(ctx, types.NamespacedName{Namespace: obj.GetNamespace(), Name: name}, svc); err != nil {
		if !apierrors.IsNotFound(err) {
			log.FromContext(ctx).Error(err, "getting service for endpointslice")
		}
		return nil
	}
	if !r.Opts.manages(svc) || svc.Spec.ExternalTrafficPolicy != corev1.ServiceExternalTrafficPolicyLocal {
		return nil
	}
	return []reconcile.Request{{NamespacedName: types.NamespacedName{Namespace: svc.Namespace, Name: svc.Name}}}
}

// String helps debugging pending tasks.
func (t pendingTask) String() string { return fmt.Sprintf("%s:%s:%s", t.Op, t.Session, t.ID) }
