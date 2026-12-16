# FAQ

### Is pulling from private registries supported?

Yes, `imagePullSecrets` on `Pod` and `ServiceAccount` level in the hooked pod definition are supported.

It is also possible to provide a list of ECRs to which authentication is handled by `k8s-image-swapper` using the same credentials as for the target registry. Please see [Configuration > Source - AWS](configuration.md#Private-registries).

### Are config changes reloaded gracefully?

Not yet, they require a pod rotation.

### Is a renewed TLS certificate picked up without a restart?

Yes. The webhook watches the files given by `--tls-cert-file` and `--tls-key-file` and reloads them when they change, for example when cert-manager renews the certificate in the mounted Secret. It also re-reads them every minute in case a file change is missed. If the new files cannot be loaded, the current certificate keeps being served and an error is logged.

These Prometheus metrics on `/metrics` help to alert on certificate problems:

* `k8s_image_swapper_tls_cert_expiry_timestamp_seconds`: expiry of the certificate being served, as a Unix timestamp.
* `k8s_image_swapper_tls_cert_reloads_total{result="success|error"}`: certificate reloads.
* `k8s_image_swapper_tls_handshake_errors_total`: failed TLS handshakes.

Log lines such as `remote error: tls: bad certificate` mean the Kubernetes API server rejected the webhook certificate. Check that it has not expired, that its DNS names match the webhook service (e.g. `<service>.<namespace>.svc`), and that the `caBundle` of the `MutatingWebhookConfiguration` matches the CA that signed it.

### What happens if the image is not found in the target registry?

Please see [Configuration > ImageCopyPolicy](configuration.md#imagecopypolicy).

### How are images with both a tag and a digest handled?

An image such as `nginx:1.27@sha256:…` is pulled from the source by its digest and pushed to the target registry under its tag, keeping the digest.
The pod is swapped to `<target>/docker.io/library/nginx:1.27@sha256:…`, so it still runs exactly that digest, and the image in the target registry stays tagged, which matters for cleanup rules that remove untagged images.
Tags are mutable upstream: when a new digest of the same tag is copied, the tag moves to it, and the older digest stays in the target registry untagged.

### What level of registry outage does this handle?

If the source image registry is not reachable it will replace the reference with the target registry reference.
If the target registry is down it will do the same. It has no notion of the target registry being up or down.

### What happens if `k8s-image-swapper` is unavailable?

Kubernetes will continue to work as if `k8s-image-swapper` was not installed.
The webhook [failure policy](https://kubernetes.io/docs/reference/access-authn-authz/extensible-admission-controllers/#failure-policy)
is set to `Ignore`.

!!! tip
    Environments with strict compliance requirements (or air-gapped) may overwrite this with `Fail` to
    avoid falling back to the public images.

### Why does the webhook never seem to be called?

With `logLevel: debug`, every pod the API server sends to `k8s-image-swapper` logs
`received admission request`. If new pods don't produce that line, the API server is not
reaching the webhook. Because the default failure policy is `Ignore`, the API server then
admits the pod unchanged and nothing appears in the `k8s-image-swapper` logs.

Things to check:

* **The API server can reach the pod on its container port (`8443`).**
  On a private GKE cluster this needs a [firewall rule](getting-started.md#firewall).
  On EKS the cluster security group must allow the control plane to reach the nodes on that port.
* **Custom CNI on EKS (e.g. Calico instead of the AWS VPC CNI).** The EKS control plane cannot
  reach pod IPs on an overlay network, so it cannot call an admission webhook served from a pod IP.
  Run the webhook on the host network instead:

    !!! example "Helm Chart"
        ```yaml
        hostNetwork: true
        ```

    With `hostNetwork: true` the container port is opened on the node, so two replicas
    cannot share a node. See also the
    [Kyverno notes on EKS](https://kyverno.io/docs/troubleshooting/#kyverno-fails-on-eks),
    which apply to any admission webhook.
* **The webhook selectors match the pod.** Check `webhook.namespaceSelector` and
  `webhook.objectSelector` in the chart values, and the
  `MutatingWebhookConfiguration` itself (`kubectl get mutatingwebhookconfiguration -o yaml`).
* **The API server's own errors.** Temporarily setting `webhook.failurePolicy: Fail` makes
  pod creation fail with the reason the webhook could not be called (TLS, timeout, connection refused)
  instead of silently skipping it.

If the webhook is called but images are not swapped, check that `config.dryRun` is `false`
(the Helm chart defaults to `true`) and that your `source.filters` don't match the pod.
A filter that evaluates to `true` skips the pod.

### Why are sidecar images not being replaced?

A Kubernetes cluster can have multiple mutating webhooks.
Mutating webhooks execute sequentiatlly and each can change a submitted object.
Changes may be applied after `k8s-image-swapper` was executed, e.g. Istio injecting a sidecar.

```
... -> k8s-image-swapper -> Istio sidecar injection --> ...
```

Kubernetes 1.15+ allows to re-run webhooks if a mutating webhook modifies an object.
The behaviour is controlled by the [Reinvocation policy](https://kubernetes.io/docs/reference/access-authn-authz/extensible-admission-controllers/#reinvocation-policy).

> reinvocationPolicy may be set to `Never` or `IfNeeded`. It defaults to Never.
>
> * `Never`: the webhook must not be called more than once in a single admission evaluation
> * `IfNeeded`: the webhook may be called again as part of the admission evaluation if the object being admitted is modified by other admission plugins after the initial webhook call.

The reinvocation policy can be set in the helm chart as follows:

!!! example "Helm Chart"
    ```yaml
    webhook:
      reinvocationPolicy: IfNeeded
    ```
