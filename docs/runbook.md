# Runbook

What to actually do when plinth misbehaves. Written for the version of me that's
half-awake. Assumes `kubectl` is pointed at the cluster; the control plane lives
in `plinth-system`, Apps live in their teams' namespaces.

First thing, every time:

```bash
kubectl -n plinth-system get pods
kubectl get apps -A                      # what plinth thinks it's managing
```

---

## "My App won't become Ready"

Start with what plinth itself is reporting — the status conditions are there
exactly so you don't have to guess:

```bash
kubectl -n <ns> get app <name> -o yaml | yq '.status'
kubectl -n <ns> describe app <name>      # events are at the bottom
```

The `Ready` condition's `reason` tells you which world you're in:

- **`AwaitingDeployment`** — plinth hasn't created the Deployment yet, or can't.
  Almost always RBAC or a wedged operator; jump to "Operator is crashlooping".
- **`InsufficientReplicas`** — the Deployment exists but pods aren't coming up.
  This is a pod problem, not a plinth problem:
  ```bash
  kubectl -n <ns> get pods -l app.kubernetes.io/name=<name>
  kubectl -n <ns> describe pod <pod>     # ImagePullBackOff? failing probe? OOMKilled?
  ```
  Common ones: a bad image tag, or a probe failing because the app doesn't serve
  the `healthPath` you gave it (the probe is HTTP only because you set healthPath;
  drop it to fall back to a TCP check).
- **`ReconcileFailed`** — plinth hit an error applying the children. The message
  is on the condition and in the operator logs. Often a quota/LimitRange in the
  namespace rejecting the pod's resources.

## "A scale-to-zero service is slow or returns 503"

A 503 with `Retry-After` from the activator means it couldn't get a pod ready
within the wait timeout (default 30s). The request was held and then gave up.

```bash
kubectl -n plinth-system logs deploy/plinth-activator --tail=100
kubectl -n <ns> get deploy <name> -w     # is it actually scaling up?
```

Walk it through:

1. **Did it try to scale up?** The activator logs the wake. If it didn't, the
   routing table doesn't know about this App — check that the App actually has
   `scaleToZero` set and that the activator's route reconciler saw it
   (restarting the activator rebuilds the table).
2. **Is it scaling but pods aren't getting Ready in time?** That's a cold-start
   that's slower than the timeout — a heavy image, a slow-starting app, or a
   node that has to scale up first. Bump `--wait-timeout` on the activator, or
   `wakeReplicas` so the first request isn't waiting on a single cold pod.
3. **404 from the activator, not 503?** The caller used a hostname the activator
   can't resolve to a namespace. Scale-to-zero services must be reached as
   `<name>.<namespace>` (e.g. `internal-tool.demo`), not a bare name — the
   activator fronts every namespace and a bare name doesn't say which one.

If a service that *should* be idle never scales down, check the idle loop:
something is still hitting it (a health checker? a scrape?), and every request
resets its idle clock. The activator only scales down what's been quiet for the
whole `idleAfter` window.

## "I can't create or update any App" (webhook errors)

If `kubectl apply` of an App hangs or fails with a webhook error like
`x509` / `connection refused` / `no endpoints available for service
"plinth-webhook"`, the validating/mutating webhook is unreachable, and because
`failurePolicy: Fail`, that blocks all App writes.

```bash
kubectl -n plinth-system get pods -l app=plinth-manager   # is the manager up?
kubectl get certificate -n plinth-system plinth-serving-cert
kubectl get validatingwebhookconfiguration plinth-validating-webhook-configuration -o yaml | grep caBundle
```

Usual causes:

1. **Manager is down** — the webhook server lives in the manager pod. Fix the
   manager (next section) and webhooks recover.
2. **Cert isn't ready / CA not injected** — cert-manager hasn't issued the cert,
   or cainjector hasn't stamped the CA bundle into the webhook config. Check
   cert-manager is healthy (`kubectl -n cert-manager get pods`) and that the
   Certificate is `Ready`.
3. **Genuinely need to create an App while the webhook is broken** — you can
   temporarily delete the webhook configurations to unblock writes, fix the root
   cause, then `kubectl apply -k config/default` to put them back. Do this
   knowingly: while they're gone, nothing is validating your Apps.

## "The operator is crashlooping"

```bash
kubectl -n plinth-system logs deploy/plinth-manager --previous --tail=200
```

- **`forbidden` / RBAC errors** — the generated ClusterRole drifted from what the
  code needs. Regenerate (`make manifests`) and re-apply. This happens if you
  added a resource type to the reconciler but didn't update the rbac markers.
- **Can't reach the API server** — usually a cluster problem, not a plinth one.
- **Leader election churn** — only one manager replica is active at a time; if
  it's flapping the lease, look for the pod getting OOMKilled or evicted.

## "ServiceMonitors aren't showing up"

That's expected if the Prometheus Operator isn't installed — plinth detects the
missing CRD and skips ServiceMonitor creation on purpose (it logs this at V(1)).
Everything else still works; you just won't get the metrics wiring until you
install the Prometheus Operator and the next reconcile picks it up.

## Handy

```bash
# Everything plinth built for one App (you wrote none of it):
kubectl -n <ns> get deploy,svc,hpa,pdb,networkpolicy,servicemonitor \
  -l app.kubernetes.io/name=<name>

# Force a reconcile without changing anything real:
kubectl -n <ns> annotate app <name> plinth.dev/poke="$(date +%s)" --overwrite

# Watch a scale-to-zero service breathe:
kubectl -n <ns> get deploy <name> -w
```
