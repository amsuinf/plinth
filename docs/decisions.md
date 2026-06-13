# Decisions

A running log of the calls I made building plinth and why. Lightweight ADRs —
enough that future-me, or someone interviewing me about this, can tell what was
a real decision from what was just the first thing that worked. Roughly oldest
to newest.

---

### Why an operator, and not a Helm chart?

This was the whole reason I built plinth. I'd already done the "ship an app with
Helm + ArgoCD" thing in another repo, and a chart is genuinely good at *packaging
something for other people to install*. But it's a templating engine — it runs
once at install time and then it's gone. It can't notice that someone deleted
your Service at 3pm and put it back. It has no opinion that survives the apply.

An operator is a control loop. It's *running*, continuously, comparing the world
to what you declared and fixing the difference. That difference between "render
once" and "reconcile forever" is the difference between a template and a
platform, and I wanted to build the platform side, because that's the muscle the
other repos don't show.

### The App abstraction: a small, opinionated spec

The design rule I held to: if a field has a default that ~95% of services want,
it doesn't go in the spec. So `kind: App` with just an `image` is a complete,
production-shaped service — two replicas, a Service, probes, a hardened pod, a
NetworkPolicy, a PodDisruptionBudget, metrics wiring. The app team writes ~10
lines; plinth writes the ~200 they'd otherwise copy-paste and get subtly wrong.

The unglamorous truth behind most "platform engineering" is that the 200 lines
of boilerplate are where the security context is wrong, the probes are missing,
and nobody set resource requests. Encoding the right answers once, in a
controller, is worth more than any amount of documentation telling people to do
it themselves.

### Hardened by default, because the easy path has to be the secure path

Every pod plinth creates runs non-root, read-only root filesystem, all
capabilities dropped, `allowPrivilegeEscalation: false`, seccomp RuntimeDefault,
and with the service account token unmounted (the app talks to no API server, so
why hand it a token?). None of this is clever. All of it is the difference
between "it works" and "I'd actually run this."

The key point is that you get it *by default* — you can't forget it, because you
never typed it. If the only way to deploy is the paved road, and the paved road
is hardened, then the secure thing and the convenient thing are the same thing.
That's the only security model that survives contact with a deadline.

One concession to reality: read-only rootfs breaks anything that writes a temp
file, so every pod gets a writable `/tmp` emptyDir. Without that, "hardened by
default" would also mean "broken by default," and people would just stop using
the platform.

### Level-triggered, owner references, and no finalizer

Reconcile doesn't care *what* changed. It reads the App and drives the world
toward it from wherever it currently is. So it's safe to call with no event,
twice in a row, or after the operator was down for an hour — there's no "handle
create vs handle update" branching anywhere, and that's on purpose. Level-
triggered is why operators are reliable; edge-triggered is how you miss an event
and drift forever.

Every object plinth creates has an owner reference back to its App. That buys two
things for free: garbage collection (delete the App, Kubernetes deletes the
children) and self-healing (delete a child, the owner-ref fires the watch, we
recreate it). There's a test that deletes a managed Deployment and asserts it
comes back.

I deliberately **didn't** add a finalizer. Finalizers are for cleaning up things
Kubernetes *won't* GC for you — an external DNS record, a cloud load balancer, a
row in someone else's database. plinth creates none of those; everything it
makes is owned and collected automatically. A finalizer with nothing external to
clean up is cargo-culting, and worse, a buggy one wedges deletion forever. The
day plinth provisions a real external resource is the day it grows a finalizer,
and not before.

### Who owns `.spec.replicas`? (The "don't fight the autoscaler" rule)

This one bit me until I was explicit about it. Three different things can own a
Deployment's replica count, and only one of them can win:

- A plain App: **plinth** owns it. Set it every reconcile.
- An autoscaled App: the **HPA** owns it. plinth sets it once at creation (to the
  HPA floor) and then never touches it again.
- A scale-to-zero App: the **activator** owns it. Same deal — set 0 at creation,
  hands off after.

If plinth stomped replicas on every reconcile for the autoscaled case, it and the
HPA would overwrite each other forever and the Deployment would flap. So the
reconciler checks "am I creating this, or does something else own scaling now?"
and backs off accordingly. Knowing when *not* to manage a field is half of
writing a good controller.

### Scale-to-zero: an activator in the request path

This is the part I'm proudest of and the part that's genuinely hard. A scale-to-
zero service is one that drops to zero pods when idle and comes back on the next
request. The trick is the *next request*: someone has to catch it, hold it, wake
the pods, and then forward it — because there's nothing running to serve it yet.

That someone is the activator: a small always-on proxy. Scale-to-zero Apps point
their front-door Service at it (via an ExternalName alias). A request to a
sleeping service lands on the activator, which scales the Deployment up, blocks
until a pod is ready (or times out with a 503 + Retry-After), then reverse-
proxies through. A separate idle loop scales things back down.

Knative does exactly this, and then does one more thing I didn't: it pulls its
activator *out* of the request path once a service is warm, using the mesh, so
you don't pay the extra hop forever. I kept the activator in-path always, because
removing it needs a mesh and a mesh is a lot of machinery for a demo. It's the
honest trade-off and it's written down rather than hidden.

### The ExternalName port-80 detail (a DNS gotcha worth knowing)

This took me embarrassingly long to get right. An ExternalName Service programs
*no* kube-proxy rules — it's a pure DNS CNAME. So when a client connects to
`myapp.ns.svc:8080`, DNS resolves the name down to the activator's ClusterIP, and
the client then connects to *that IP on port 8080*. Which means the port the
caller actually hits is the one the **activator's** Service exposes, not the
app's container port.

So the platform's edge port for scale-to-zero services is fixed (80, with 8080
also exposed for the common convention), decoupled from whatever port the
container listens on. Callers reach a sleepy service by its name on port 80; the
activator proxies to the real container port internally. If you don't know this,
you wire it up to the container port, it silently doesn't route, and you lose an
afternoon. Now it's a comment in the code and a paragraph here.

### Request coalescing with singleflight

When a popular-but-sleepy service wakes up, it often wakes up *hard* — a burst of
requests arrives at once, all to a service with zero pods. Naively, each of those
requests would fire its own "scale up" patch, and you'd stampede the API server
with 50 identical writes at the exact moment the service is most fragile.

So concurrent requests for the same cold target collapse into a single scale-up
via `singleflight`: the first one does the work, the rest wait on its result.
There's a test that fires 50 concurrent requests at a cold service and asserts
exactly one scale-up happens.

### The activator is single-replica, on purpose

The "last request seen" clock that drives scale-down lives in the activator's
memory. Two activator replicas would have two clocks: replica A serves a request
and thinks the service is warm, replica B saw nothing and scales it to zero out
from under A. So the activator runs as a single replica, and I wrote that down
rather than shipping a quietly-racy two-replica Deployment.

The real fix — what Knative does — is to make the "is this idle" signal come from
somewhere shared (a metrics pipeline) instead of each replica's local memory.
That's the first thing I'd build if this needed to scale horizontally. For a
portfolio demo, one honest replica beats two dishonest ones.

### TCP probes by default, HTTP if you ask

The only thing the platform can assume about an arbitrary image is that it opens
the port it told me about. So the default readiness/liveness probe is a TCP dial.
If you set `healthPath`, you get real HTTP health checks instead — which catch a
wedged process that's still holding the port open.

The webhook *warns* (doesn't block) if you turn on scale-to-zero without a
healthPath, because that combo is a subtle foot-gun: the pod can pass a TCP probe
a beat before the app is actually ready, and the activator will proxy the held
request straight into that gap. A real readiness signal closes it.

### Memory limit, no CPU limit

Defaulted resources set a CPU *request* and a memory *request and limit* — but no
CPU limit. A memory limit is a hard safety bound (OOM the offender, protect the
node from a leak taking everything down with it). A CPU limit just throttles you
below capacity you could otherwise burst into, for no safety benefit, and it's a
classic cause of mysterious p99 latency. Request CPU, limit memory. This is the
modern consensus and I baked it into the default.

### ServiceMonitor as an unstructured object

plinth wires each App into Prometheus with a ServiceMonitor — but lots of clusters
don't run the Prometheus Operator, and an operator that hard-fails reconciliation
because an optional integration is missing is useless on those clusters. So I
build the ServiceMonitor as an `unstructured.Unstructured` (no compile-time
dependency on the monitoring API, one less thing in go.mod) and treat "no such
kind" as "fine, skip it, move on." Optional integrations should be optional.

### NetworkPolicy: lock down ingress, leave egress alone

Each App gets a NetworkPolicy that restricts ingress to the one port it declared
— so a debug port or a sidecar isn't reachable just because the pod is. I
deliberately did *not* add a default-deny egress policy. Egress lockdown is the
right call for a hardened tenant, but as a blanket platform default it breaks
DNS, metrics, and half of what apps legitimately do, and then every team's first
experience of the platform is filing a ticket to talk to the thing they need.
Ingress scoping is the high-value, low-surprise half; egress lockdown is opt-in.

### cert-manager CA injection, wired by hand

The admission webhook needs a serving cert the API server trusts. cert-manager
issues it and its cainjector stamps the CA bundle into the webhook configs via an
`inject-ca-from` annotation. Kubebuilder normally wires this with a pile of
kustomize variable-substitutions and replacements; I pinned the real names by
hand instead, because plinth installs into a fixed namespace with fixed names and
all that indirection bought me nothing but a config I couldn't read. The webhook
configs also exclude `kube-system` and `plinth-system` from interception, so the
platform can never deadlock on its own admission during bootstrap.

### Kustomize, not Helm (again the contrast)

My other repos use Helm. plinth uses Kustomize, partly for the contrast but mostly
because for installing *my own* fixed control plane — not packaging something
configurable for strangers — overlays are less machinery than a templated chart.
Different tools, different jobs. Helm earns its place when there are knobs to
expose; plinth's install has none worth exposing.

### Testing: envtest for the controller, fakes for the activator

The controller tests run against a real API server (etcd + kube-apiserver via
envtest). There's no kubelet, so pods never actually go Running — but that's
fine, because what I'm testing is that the operator translates an App into the
right *objects* and keeps them there, which is API-server-level behaviour. Pod
readiness is the kubelet's job, not plinth's.

The activator's interesting logic (wake-on-request, coalescing, idle scale-down)
is tested with plain fakes and an httptest backend, no cluster at all — because I
deliberately kept that logic free of Kubernetes types behind a `Scaler` and a
`Router` interface. The hard stuff being unit-testable in milliseconds is not an
accident; it's why I drew the interface there.

## What I'd do with more time

- **Take the activator out of the warm path.** The Knative move — once a service
  is up, route directly to it and only fall back to the activator from zero. Needs
  a mesh or a smarter data path, but it's the right end state.
- **Scale the activator horizontally** by sourcing the idle signal from metrics
  instead of per-replica memory (see the single-replica note above).
- **A conversion webhook and a v1beta1.** Right now there's one API version. The
  moment you have real users, you need to be able to evolve the schema without
  breaking their stored objects, and that means conversion.
- **Progressive rollout awareness** — surface a proper Progressing condition tied
  to the Deployment's rollout, and optionally drive an Argo Rollout instead of a
  plain Deployment for Apps that want canaries.
- **Per-App IRSA** — let an App declare it needs an AWS role and have plinth wire
  the IRSA annotation + trust policy. The EKS module already enables IRSA for it.
