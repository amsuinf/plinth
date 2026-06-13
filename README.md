# plinth

A small internal developer platform, built as a Kubernetes operator. You hand it
a ~10-line `App`, and it compiles that into the dozen objects you'd otherwise
copy-paste and get subtly wrong — a hardened Deployment, a Service, autoscaling,
a PodDisruptionBudget, a NetworkPolicy, metrics wiring — and then it *keeps* them
that way. Delete one and it grows back.

I built it because my other repos show me *using* Kubernetes. This one extends
it. The interesting jump is from "I can deploy an app the modern way" to "I can
build the paved road other people deploy on," and that road is made of custom
resources and a reconcile loop, not Helm templates.

The part I'm actually proud of is **scale-to-zero**: an App can idle down to zero
pods and the platform will wake it, holding the first request while a pod comes
up. That's a real activator data path, not a cron job that flips replicas.

```bash
make kind-up      # kind cluster + cert-manager + plinth + two sample Apps
kubectl get apps -A
```

---

## The pitch, concretely

Here's a complete, production-shaped service:

```yaml
apiVersion: plinth.dev/v1alpha1
kind: App
metadata:
  name: web
  namespace: demo
spec:
  image: ghcr.io/asif/plinth-echo:0.1.0
  port: 8080
  healthPath: /healthz
  autoscaling:
    minReplicas: 2
    maxReplicas: 6
    targetCPUUtilization: 70
```

You wrote ten lines. plinth wrote the Deployment (non-root, read-only rootfs, all
caps dropped, seccomp on, service-account token unmounted), the Service, the HPA,
a PodDisruptionBudget, a NetworkPolicy scoping ingress to your port, topology
spread across nodes, and a ServiceMonitor if Prometheus is around. The security
context you didn't type is the security context you can't get wrong.

That's the whole thesis: **make the easy path and the secure path the same
path.** A platform that hands you production hygiene for free beats any amount of
documentation asking you to remember it.

```bash
# everything plinth built from those ten lines:
kubectl -n demo get deploy,svc,hpa,pdb,networkpolicy -l app.kubernetes.io/name=web
```

## How it works

It's a standard controller-runtime operator. One controller watches `App`
resources and reconciles the children; an admission webhook defaults and
validates them on the way in.

```
   kubectl apply App
         │
         ▼
   ┌───────────────┐   admission   ┌──────────────────────────┐
   │ webhook        │ ────────────► │ stored App (defaulted,    │
   │ default+validate│              │ validated)               │
   └───────────────┘               └─────────────┬────────────┘
                                                  │ watch
                                                  ▼
                                         ┌──────────────────┐
                                         │  App controller   │  reconcile loop
                                         └─────────┬────────┘
                  owns (owner refs → GC + self-heal)│
        ┌───────────┬───────────┬──────────┬───────┴────┬─────────────┐
        ▼           ▼           ▼          ▼            ▼             ▼
   Deployment    Service       HPA        PDB     NetworkPolicy  ServiceMonitor
```

The loop is **level-triggered**: it doesn't care what changed, it reads the App
and drives reality toward it from wherever it is. That's what makes it safe to
run twice in a row, or after the operator was down for an hour — and it's why
there's no "create vs update" branching anywhere in the reconciler.

Because every child carries an owner reference back to its App, you get garbage
collection and self-healing for free. There's a test that deletes a managed
Deployment and watches plinth put it straight back.

## Scale-to-zero (the good part)

Set `scaleToZero` and the App becomes a service that sleeps when idle:

```yaml
spec:
  image: ghcr.io/asif/plinth-echo:0.1.0
  port: 8080
  healthPath: /healthz
  scaleToZero:
    idleAfter: 2m
    wakeReplicas: 1
```

After two idle minutes it drops to zero pods. The next request doesn't get a
connection-refused — it gets *held* while a pod spins up, then proxied through:

```
  request to a SLEEPING service
        │
        ▼  (front Service is an ExternalName → activator)
   ┌───────────┐   1. scale Deployment 0→1
   │ activator │   2. block until a pod is Ready (or 503 + Retry-After)
   │  (proxy)  │   3. reverse-proxy the held request to the now-warm pod
   └─────┬─────┘
         │ proxy to <name>-direct Service
         ▼
   ┌───────────┐
   │  the pod   │ (just came up)
   └───────────┘

  meanwhile, an idle loop scales anything untouched past idleAfter back to zero.
```

The activator logic lives in [`internal/activator`](internal/activator/activator.go)
and it's deliberately free of Kubernetes types — it talks to a `Scaler` and a
`Router` interface, which is why the hard behaviour (wake-on-request, request
coalescing, idle scale-down) is unit-tested in milliseconds with no cluster.

A few things I got right that aren't obvious:

- **Request coalescing.** A burst of requests to a cold service collapses into a
  *single* scale-up via `singleflight`, instead of 50 requests firing 50 identical
  scale patches and stampeding the API server. There's a test for exactly that.
- **The ExternalName port gotcha.** An ExternalName Service is pure DNS, so the
  port a caller hits is the activator's, not the container's. The edge port is
  fixed at 80; the activator proxies to the real container port internally. This
  is the kind of thing that silently doesn't route if you don't know it — it's
  documented in [docs/decisions.md](docs/decisions.md).
- **It's honest about its limits.** The activator runs as a single replica
  because the idle clock is in-memory; two replicas would scale each other's
  traffic to zero. The fix (a shared metrics signal, à la Knative) is written
  down, not pretended away.

## What I deliberately didn't manage

Restraint is a feature, so a few non-obvious calls (all expanded in the decisions
doc):

- **No finalizer.** Everything plinth creates is owned and garbage-collected by
  Kubernetes. A finalizer with nothing *external* to clean up is ceremony that
  can wedge deletion. The day plinth provisions a cloud resource is the day it
  gets one.
- **plinth never fights an autoscaler.** For autoscaled and scale-to-zero Apps it
  sets the replica count once and then leaves `.spec.replicas` alone forever, so
  it and the HPA (or activator) don't overwrite each other into a flapping loop.
- **No default-deny egress.** Ingress is scoped to the declared port; egress is
  left open, because a blanket egress lockdown breaks DNS and metrics and makes
  every team's first platform interaction a support ticket.

## Layout

```
api/v1alpha1        the App CRD — spec, status conditions, the contract
internal/controller the reconcile loop + the resource builders (read this one)
internal/activator  scale-to-zero: the proxy, the scaler, the idle loop
internal/webhook     defaulting (Burstable QoS) + validation (no :latest, etc.)
cmd/manager          the operator binary
cmd/activator        the scale-to-zero data path
cmd/echo             a tiny demo workload for the samples to point at
config/              kustomize: CRD, RBAC, manager, activator, webhook, certs
terraform/           VPC + EKS module, composed per-env (dev/prod)
docs/decisions.md    why things are the way they are (the interesting read)
docs/runbook.md      what to do when it misbehaves
```

## Running it

**Locally** (kind — builds images, loads them, installs cert-manager + plinth +
the samples):

```bash
make kind-up
```

**On AWS:**

```bash
cd terraform/envs/dev && terraform init && terraform apply
# Terraform builds the VPC + EKS cluster and installs cert-manager (plinth's one
# hard prerequisite). plinth itself is GitOps' job, not Terraform's:
aws eks update-kubeconfig --region us-east-1 --name plinth-dev
kubectl apply -k config/default
```

Keeping "what the cluster *is*" in Terraform and "what *runs* on it" in git is
the same separation my other repos use, and it's the one that scales.

## Tests

```bash
make test          # full suite, including the envtest controller tests
make test-unit     # just the fast ones (activator + webhook), no cluster needed
```

The controller tests run against a real API server via envtest (no kubelet, so
they assert on objects, not running pods). The activator and webhook logic is
pure-function tested with fakes. `make kind-up` is how I check the end-to-end
behaviour the unit tests can't — actually watching a service breathe.

## Stack

Go · controller-runtime / kubebuilder-style CRD · admission webhooks ·
cert-manager · Kustomize · Prometheus (ServiceMonitor) · Kubernetes (HPA, PDB,
NetworkPolicy) · Terraform (EKS) · GitHub Actions · Trivy · envtest

MIT. Built as a portfolio piece, so the prose is honest about what's production-
grade and what's a deliberate shortcut — pretending otherwise is how you get
caught out in the interview.
