package controller

import (
	"context"

	appsv1 "k8s.io/api/apps/v1"
	autoscalingv2 "k8s.io/api/autoscaling/v2"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	policyv1 "k8s.io/api/policy/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/log"

	plinthv1alpha1 "github.com/asif/plinth/api/v1alpha1"
)

// The labels every object plinth creates carries. labelApp is the one the
// Deployment selector and the Services key off, so it has to be stable for the
// life of the App — a Deployment's selector is immutable, change it and you're
// recreating the workload. The app.kubernetes.io/* labels are there because
// every dashboard, kubectl selector and policy in the ecosystem expects them.
const (
	labelApp       = "plinth.dev/app"
	labelRole      = "plinth.dev/role" // "backend" (scrapeable) vs "frontend" (the ExternalName shim)
	labelName      = "app.kubernetes.io/name"
	labelManagedBy = "app.kubernetes.io/managed-by"
	managedBy      = "plinth"

	containerName = "app"
	portName      = "http"
)

func (r *AppReconciler) labels(app *plinthv1alpha1.App) map[string]string {
	return map[string]string{
		labelApp:       app.Name,
		labelName:      app.Name,
		labelManagedBy: managedBy,
	}
}

// effectiveFloor is the minimum number of pods this App runs at when nothing is
// pushing it up. Scale-to-zero floors at 0; an autoscaled App floors at its
// HPA minimum; a plain App floors at its replica count.
func effectiveFloor(app *plinthv1alpha1.App) int32 {
	switch {
	case app.Spec.ScaleToZero != nil:
		return 0
	case app.Spec.Autoscaling != nil:
		return app.Spec.Autoscaling.MinReplicas
	default:
		return app.Spec.Replicas
	}
}

// reconcileDeployment is the one that matters. The subtlety is who owns
// .spec.replicas: for a plain App, we do. For an autoscaled App the HPA owns
// it, and for a scale-to-zero App the activator owns it — so in those two cases
// we set replicas exactly once, at creation, and never touch it again. Stomping
// replicas on every reconcile would mean the operator and the autoscaler fight
// each other forever, which is a classic way to make a Deployment flap.
func (r *AppReconciler) reconcileDeployment(ctx context.Context, app *plinthv1alpha1.App) error {
	dep := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: app.Name, Namespace: app.Namespace}}
	_, err := controllerutil.CreateOrUpdate(ctx, r.Client, dep, func() error {
		dep.Labels = r.labels(app)

		creating := dep.CreationTimestamp.IsZero()
		if creating {
			// Selector is immutable, so only ever set it on the initial create.
			dep.Spec.Selector = &metav1.LabelSelector{MatchLabels: map[string]string{labelApp: app.Name}}
		}
		switch {
		case app.Spec.ScaleToZero != nil:
			if creating {
				dep.Spec.Replicas = ptr.To[int32](0) // born asleep; the activator wakes it
			}
		case app.Spec.Autoscaling != nil:
			if creating {
				dep.Spec.Replicas = ptr.To(app.Spec.Autoscaling.MinReplicas)
			}
		default:
			dep.Spec.Replicas = ptr.To(app.Spec.Replicas)
		}

		dep.Spec.Template.ObjectMeta.Labels = r.labels(app)
		dep.Spec.Template.Spec = r.podSpec(app)
		return controllerutil.SetControllerReference(app, dep, r.Scheme)
	})
	return err
}

func (r *AppReconciler) podSpec(app *plinthv1alpha1.App) corev1.PodSpec {
	probe := r.probe(app)
	spec := corev1.PodSpec{
		AutomountServiceAccountToken: ptr.To(false), // the app talks to no API server
		SecurityContext: &corev1.PodSecurityContext{
			RunAsNonRoot:   ptr.To(true),
			SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
		},
		Containers: []corev1.Container{{
			Name:  containerName,
			Image: app.Spec.Image,
			Ports: []corev1.ContainerPort{{Name: portName, ContainerPort: app.Spec.Port}},
			Env:   app.Spec.Env,
			// nil-safe: an empty slice marshals the same as omitting it.
			EnvFrom:        app.Spec.EnvFrom,
			Resources:      app.Spec.Resources,
			ReadinessProbe: probe,
			LivenessProbe:  probe.DeepCopy(),
			SecurityContext: &corev1.SecurityContext{
				AllowPrivilegeEscalation: ptr.To(false),
				ReadOnlyRootFilesystem:   ptr.To(true),
				RunAsNonRoot:             ptr.To(true),
				Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}},
			},
			// Read-only rootfs would break anything that writes a temp file, so
			// we give every pod a writable /tmp. It's the one escape hatch that
			// keeps "hardened by default" from also meaning "broken by default".
			VolumeMounts: []corev1.VolumeMount{{Name: "tmp", MountPath: "/tmp"}},
		}},
		Volumes: []corev1.Volume{{
			Name:         "tmp",
			VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}},
		}},
	}

	// Spread pods across nodes when there's more than one, so a single node
	// going down doesn't take the whole service with it. Soft (ScheduleAnyway)
	// because a hard constraint that can't be satisfied is worse than imperfect
	// spreading — it leaves pods Pending.
	if effectiveFloor(app) > 1 || app.Spec.Autoscaling != nil {
		spec.TopologySpreadConstraints = []corev1.TopologySpreadConstraint{{
			MaxSkew:           1,
			TopologyKey:       "kubernetes.io/hostname",
			WhenUnsatisfiable: corev1.ScheduleAnyway,
			LabelSelector:     &metav1.LabelSelector{MatchLabels: map[string]string{labelApp: app.Name}},
		}}
	}
	return spec
}

// probe returns an HTTP probe if the App declared a health path, otherwise a
// plain TCP dial. TCP is the honest default: the only thing the platform can
// assume about an arbitrary image is that it opens the port it told us about.
func (r *AppReconciler) probe(app *plinthv1alpha1.App) *corev1.Probe {
	p := &corev1.Probe{
		InitialDelaySeconds: 2,
		PeriodSeconds:       5,
		TimeoutSeconds:      2,
		FailureThreshold:    3,
	}
	if app.Spec.HealthPath != "" {
		p.HTTPGet = &corev1.HTTPGetAction{
			Path: app.Spec.HealthPath,
			Port: intstr.FromString(portName),
		}
	} else {
		p.TCPSocket = &corev1.TCPSocketAction{Port: intstr.FromString(portName)}
	}
	return p
}

// reconcileService builds the front door. For a normal App that's a ClusterIP
// pointing at the pods. For a scale-to-zero App it's an ExternalName aliased to
// the activator (which fields the request, wakes the pods, and proxies), plus a
// separate "-direct" ClusterIP the activator dials to reach the real pods.
func (r *AppReconciler) reconcileService(ctx context.Context, app *plinthv1alpha1.App) error {
	svc := &corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: app.Name, Namespace: app.Namespace}}
	_, err := controllerutil.CreateOrUpdate(ctx, r.Client, svc, func() error {
		svc.Labels = r.labels(app)
		if app.Spec.ScaleToZero != nil {
			// Hand traffic to the activator. Clear any ClusterIP that a previous
			// (non-STZ) incarnation left behind, or the API rejects the switch.
			svc.Labels[labelRole] = "frontend"
			svc.Spec.Type = corev1.ServiceTypeExternalName
			svc.Spec.ExternalName = r.ActivatorService
			svc.Spec.ClusterIP = ""
			svc.Spec.ClusterIPs = nil
			svc.Spec.Selector = nil
			// Port 80, not the container port. An ExternalName Service programs
			// no kube-proxy rules — it's a pure DNS CNAME to the activator — so
			// the port a caller actually connects to is the one the *activator's*
			// Service exposes, not this one. Fixing the edge port at 80 (and 8080)
			// on the activator decouples "how you reach a sleepy service" from its
			// container port. This field is really just documentation; the routing
			// truth lives on the activator Service. (See docs/decisions.md.)
			svc.Spec.Ports = []corev1.ServicePort{{
				Name: portName, Port: 80, Protocol: corev1.ProtocolTCP,
			}}
		} else {
			svc.Labels[labelRole] = "backend"
			svc.Spec.Type = corev1.ServiceTypeClusterIP
			svc.Spec.ExternalName = ""
			svc.Spec.Selector = map[string]string{labelApp: app.Name}
			svc.Spec.Ports = []corev1.ServicePort{{
				Name: portName, Port: app.Spec.Port, TargetPort: intstr.FromString(portName), Protocol: corev1.ProtocolTCP,
			}}
		}
		return controllerutil.SetControllerReference(app, svc, r.Scheme)
	})
	if err != nil {
		return err
	}

	// The direct backend Service exists only for scale-to-zero Apps.
	direct := &corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: app.Name + "-direct", Namespace: app.Namespace}}
	if app.Spec.ScaleToZero == nil {
		return deleteIfExists(ctx, r.Client, direct)
	}
	_, err = controllerutil.CreateOrUpdate(ctx, r.Client, direct, func() error {
		direct.Labels = r.labels(app)
		direct.Labels[labelRole] = "backend"
		direct.Spec.Type = corev1.ServiceTypeClusterIP
		direct.Spec.Selector = map[string]string{labelApp: app.Name}
		direct.Spec.Ports = []corev1.ServicePort{{
			Name: portName, Port: app.Spec.Port, TargetPort: intstr.FromString(portName), Protocol: corev1.ProtocolTCP,
		}}
		return controllerutil.SetControllerReference(app, direct, r.Scheme)
	})
	return err
}

func (r *AppReconciler) reconcileAutoscaling(ctx context.Context, app *plinthv1alpha1.App) error {
	hpa := &autoscalingv2.HorizontalPodAutoscaler{ObjectMeta: metav1.ObjectMeta{Name: app.Name, Namespace: app.Namespace}}
	if app.Spec.Autoscaling == nil {
		return deleteIfExists(ctx, r.Client, hpa)
	}
	_, err := controllerutil.CreateOrUpdate(ctx, r.Client, hpa, func() error {
		hpa.Labels = r.labels(app)
		hpa.Spec = autoscalingv2.HorizontalPodAutoscalerSpec{
			ScaleTargetRef: autoscalingv2.CrossVersionObjectReference{
				APIVersion: "apps/v1", Kind: "Deployment", Name: app.Name,
			},
			MinReplicas: ptr.To(app.Spec.Autoscaling.MinReplicas),
			MaxReplicas: app.Spec.Autoscaling.MaxReplicas,
			Metrics: []autoscalingv2.MetricSpec{{
				Type: autoscalingv2.ResourceMetricSourceType,
				Resource: &autoscalingv2.ResourceMetricSource{
					Name: corev1.ResourceCPU,
					Target: autoscalingv2.MetricTarget{
						Type:               autoscalingv2.UtilizationMetricType,
						AverageUtilization: ptr.To(app.Spec.Autoscaling.TargetCPUUtilization),
					},
				},
			}},
		}
		return controllerutil.SetControllerReference(app, hpa, r.Scheme)
	})
	return err
}

// reconcilePDB only bothers when the App runs at least two pods. A
// PodDisruptionBudget over a single-replica workload is a trap: it can block a
// node drain forever (you can't evict the one pod without violating it) while
// providing no actual availability, because one pod was never highly available
// to begin with.
func (r *AppReconciler) reconcilePDB(ctx context.Context, app *plinthv1alpha1.App) error {
	pdb := &policyv1.PodDisruptionBudget{ObjectMeta: metav1.ObjectMeta{Name: app.Name, Namespace: app.Namespace}}
	if effectiveFloor(app) < 2 {
		return deleteIfExists(ctx, r.Client, pdb)
	}
	_, err := controllerutil.CreateOrUpdate(ctx, r.Client, pdb, func() error {
		pdb.Labels = r.labels(app)
		maxUnavailable := intstr.FromInt32(1)
		pdb.Spec = policyv1.PodDisruptionBudgetSpec{
			MaxUnavailable: &maxUnavailable,
			Selector:       &metav1.LabelSelector{MatchLabels: map[string]string{labelApp: app.Name}},
		}
		return controllerutil.SetControllerReference(app, pdb, r.Scheme)
	})
	return err
}

// reconcileNetworkPolicy locks ingress down to the one port the App declared.
// It deliberately doesn't restrict egress — a default-deny egress policy is the
// right call for a locked-down tenant, but as a blanket platform default it
// breaks DNS, metrics push, and half of what apps actually do, and then every
// team's first interaction with the platform is filing a ticket. Ingress
// scoping is the high-value, low-surprise half; egress lockdown is opt-in.
func (r *AppReconciler) reconcileNetworkPolicy(ctx context.Context, app *plinthv1alpha1.App) error {
	np := &networkingv1.NetworkPolicy{ObjectMeta: metav1.ObjectMeta{Name: app.Name, Namespace: app.Namespace}}
	_, err := controllerutil.CreateOrUpdate(ctx, r.Client, np, func() error {
		np.Labels = r.labels(app)
		tcp := corev1.ProtocolTCP
		port := intstr.FromString(portName)
		np.Spec = networkingv1.NetworkPolicySpec{
			PodSelector: metav1.LabelSelector{MatchLabels: map[string]string{labelApp: app.Name}},
			PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeIngress},
			Ingress: []networkingv1.NetworkPolicyIngressRule{{
				Ports: []networkingv1.NetworkPolicyPort{{Protocol: &tcp, Port: &port}},
			}},
		}
		return controllerutil.SetControllerReference(app, np, r.Scheme)
	})
	return err
}

// reconcileServiceMonitor wires the App into Prometheus — but only if the
// Prometheus Operator's CRDs are actually installed. Lots of clusters don't run
// it, and an operator that hard-fails reconciliation because an optional
// integration is missing is an operator that's useless on those clusters. So we
// build the ServiceMonitor as an unstructured object (no compile-time dep on
// the monitoring API) and treat "no such kind" as "fine, skip it".
func (r *AppReconciler) reconcileServiceMonitor(ctx context.Context, app *plinthv1alpha1.App) (skipped bool, err error) {
	sm := &unstructured.Unstructured{}
	sm.SetGroupVersionKind(schema.GroupVersionKind{Group: "monitoring.coreos.com", Version: "v1", Kind: "ServiceMonitor"})
	sm.SetName(app.Name)
	sm.SetNamespace(app.Namespace)

	_, err = controllerutil.CreateOrUpdate(ctx, r.Client, sm, func() error {
		sm.SetLabels(r.labels(app))
		spec := map[string]any{
			"selector": map[string]any{
				"matchLabels": map[string]any{labelApp: app.Name, labelRole: "backend"},
			},
			"endpoints": []any{
				map[string]any{"port": portName, "path": "/metrics", "interval": "30s"},
			},
		}
		if err := unstructured.SetNestedField(sm.Object, spec, "spec"); err != nil {
			return err
		}
		return controllerutil.SetControllerReference(app, sm, r.Scheme)
	})
	if err != nil && apimeta.IsNoMatchError(err) {
		log.FromContext(ctx).V(1).Info("Prometheus Operator CRDs not installed; skipping ServiceMonitor")
		return true, nil
	}
	return false, err
}

func deleteIfExists(ctx context.Context, c client.Client, obj client.Object) error {
	err := c.Delete(ctx, obj)
	if apierrors.IsNotFound(err) {
		return nil
	}
	return err
}
