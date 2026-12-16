# Configuration

The configuration is managed via the config file `.k8s-image-swapper.yaml`.
Some options can be overridden via parameters, e.g. `--dry-run`.

## Dry Run

The option `dryRun` runs the webhook without taking any action: no repository is created, no image is copied
and pods are admitted unchanged. Each copy and swap it would make is logged instead
(`dry-run: would copy image` and `dry-run: would set new container image`), so you can check the result before
turning it off. With `imageSwapPolicy: exists` the target registry is still asked whether an image exists.

It is off by default. The `--dry-run` flag overrides the config file.

!!! example
    ```yaml
    dryRun: true
    ```

!!! warning
    Before 2.0.0 this option had no effect. The Helm chart sets `config.dryRun: true` by default, so if you relied
    on that default, set `config.dryRun: false` before upgrading or images stop being swapped.

## Log Level & Format

The option `logLevel` & `logFormat` allow to adjust the verbosity and format (e.g. `json`, `console`).

!!! example
    ```yaml
    logLevel: debug
    logFormat: console
    ```

## ImageSwapPolicy

The option `imageSwapPolicy` (default: `exists`) defines the mutation strategy used.

* `always`: Will always swap the image regardless of the image existence in the target registry.
            This can result in pods ending in state ImagePullBack if images fail to be copied to the target registry.
* `exists`: Only swaps the image if it exits in the target registry.
            This can result in pods pulling images from the source registry, e.g. the first pod pulls
            from source registry, subsequent pods pull from target registry.

## ImageCopyPolicy

The option `imageCopyPolicy` (default: `delayed`) defines the image copy strategy used.

* `delayed`: Submits the copy job to a process queue and moves on.
* `immediate`: Submits the copy job to a process queue and waits for it to finish (deadline defined by `imageCopyDeadline`).
* `force`: Attempts to immediately copy the image (deadline defined by `imageCopyDeadline`).
* `none`: Do not copy the image.

## ImageCopyDeadline

The option `imageCopyDeadline` (default: `8s`) defines the duration after which the image copy if aborted.

This option only applies for `immediate` and `force` image copy strategies.

## ImageRefreshInterval

An image given by tag, such as `nginx:latest`, can move on in its source registry after it has been copied.
k8s-image-swapper finds out by comparing the digest of the source image with the digest of its copy.
It asks both registries with a `HEAD` request, which Docker Hub
[doesn't count as a pull](https://docs.docker.com/docker-hub/usage/pulls/), and copies the image again only when the digests differ.

* Containers with `imagePullPolicy: Always` are compared on every pod admission.
  Kubernetes sets `Always` for images tagged `latest` or without a tag when no pull policy is given.
* Other containers are compared at most once per `imageRefreshInterval` (default: `0s`, off) for each image.
* Images given by digest never change, so they are never compared.

If a digest can't be read, the image is copied as it was before digests were compared.

With `imageCopyArchitectures`, the copy has a digest of its own, so the source digest of the last copy is remembered instead.
After a restart of k8s-image-swapper, each such image is copied once more before the remembered digest takes over.

!!! example
    ```yaml
    imageRefreshInterval: 24h
    ```

The refresh keeps the target registry up to date. Whether a node pulls the new image still depends on the pod's `imagePullPolicy`:
with `IfNotPresent`, a node that already has the tag keeps using the image it has.

## ImageCopySkipRegistries

The option `imageCopySkipRegistries` (default: empty) lists source registries whose images are swapped but never copied.
Use it when the target registry already serves those images itself, for example through an
[ECR pull through cache](https://docs.aws.amazon.com/AmazonECR/latest/userguide/pull-through-cache.html).
Images from all other registries are copied as usual.

!!! example
    ```yaml
    imageSwapPolicy: always
    imageCopySkipRegistries:
      - docker.io
      - ghcr.io
      - quay.io
      - registry.k8s.io
    ```

Entries are matched against the registry domain of the image, after the image name is normalized:

* Images without a registry, such as `nginx`, come from `docker.io`.
  `registry-1.docker.io` and `index.docker.io` are accepted as aliases for `docker.io`.
* Matching ignores case and only compares the domain, so `ghcr.io/my-org` never matches.

### ECR pull through cache

k8s-image-swapper swaps `ghcr.io/org/app:1.0` to `<account>.dkr.ecr.<region>.amazonaws.com/ghcr.io/org/app:1.0`.
An ECR pull through cache rule serves that path when its repository prefix is the source registry's domain:

```shell
aws ecr create-pull-through-cache-rule \
  --ecr-repository-prefix ghcr.io \
  --upstream-registry-url ghcr.io \
  --credential-arn arn:aws:secretsmanager:<region>:<account>:secret:ecr-pullthroughcache/ghcr
```

Use `docker.io` as the prefix for Docker Hub (upstream URL `registry-1.docker.io`) and `registry.k8s.io` for Kubernetes.
Docker Hub, GitHub, GitLab and Azure need credentials in AWS Secrets Manager; ECR Public, Quay and Kubernetes don't.
Registries that ECR can't cache stay out of `imageCopySkipRegistries` and are copied as before.

Things to keep in mind:

* ECR caches an image on its first pull. The identity that pulls it, usually the node role, needs
  `ecr:BatchImportUpstreamImage` and, for new repositories, `ecr:CreateRepository`
  (see [the IAM requirements](https://docs.aws.amazon.com/AmazonECR/latest/userguide/pull-through-cache-iam.html)).
* Use `imageSwapPolicy: always`. With `exists`, the image is only swapped once it is already in the cache.
* With `always`, a skipped registry without a matching pull through cache rule ends in `ImagePullBackOff`.
* Don't let k8s-image-swapper copy into pull through cache repositories. AWS doesn't support pushing to them.

## ImageReplicatedRegistries

The option `imageReplicatedRegistries` (default: empty) lists source registries whose images the target registry already holds
under the same repository path, for example through
[ECR cross-region replication](https://docs.aws.amazon.com/AmazonECR/latest/userguide/replication.html).
Their images are swapped to the replica in the target registry and never copied.
Images from all other registries are copied as usual.

With the target registry in `us-east-1` and this configuration,
`123456789012.dkr.ecr.eu-west-1.amazonaws.com/app:42` is swapped to `123456789012.dkr.ecr.us-east-1.amazonaws.com/app:42`.
Without the option, it would be copied to `123456789012.dkr.ecr.us-east-1.amazonaws.com/123456789012.dkr.ecr.eu-west-1.amazonaws.com/app:42`.

!!! example
    ```yaml
    imageSwapPolicy: exists
    imageReplicatedRegistries:
      - 123456789012.dkr.ecr.eu-west-1.amazonaws.com

    target:
      type: aws
      aws:
        accountId: "123456789012"
        region: us-east-1
    ```

Entries are matched against the registry domain of the image in the same way as [`imageCopySkipRegistries`](#imagecopyskipregistries).

Things to keep in mind:

* The replica is the target registry with the source domain left out, so `target.aws.prefix` is added to it as well.
  Leave the prefix empty unless the replicated repositories carry it too.
* Use `imageSwapPolicy: exists`. A pod is then swapped once replication has reached the target registry, and keeps
  the source image until then. With `always`, a pod started before the image is replicated ends in `ImagePullBackOff`.
* A filter that excludes the source registry also excludes its images from the swap. Remove such a filter.

## ImageBackend

The option `imageBackend` (default: `native`) selects how images are inspected and copied.

!!! warning "Breaking change in 2.0"
    Before 2.0, k8s-image-swapper always used skopeo. Since 2.0 the default is `native`.
    To keep the old behaviour, set `imageBackend: skopeo`.

* `native`: inspects and copies images inside the webhook process with the
            [go.podman.io/image](https://github.com/podman-container-tools/container-libs) library, which skopeo is built on.
            Credentials stay in memory and no extra process is started.
* `skopeo`: runs the [skopeo](https://github.com/containers/skopeo) binary, which the image still ships, for every lookup and copy,
            as versions before 2.0 did. Registry credentials are handed to it in a temporary auth file that only the webhook can read,
            never on the command line.

There is no automatic fallback between the two. If the native backend causes problems, switch back to `skopeo` and
[open an issue](https://github.com/estahn/k8s-image-swapper/issues) so it can be fixed.

Both backends copy all architectures of an image unless `imageCopyArchitectures` is set (native only).
They copy every image unless `imageVerification` is set. Set `imageCopySignatures` to copy cosign signatures with the image.

!!! example
    ```yaml
    imageBackend: skopeo
    ```

## ImageCopyArchitectures

By default every architecture of a multi-architecture image is copied. An image on Docker Hub often has five or more,
and each one means more manifest requests to Docker Hub, which count towards its pull limit, and more storage in the target registry.

The option `imageCopyArchitectures` (default: empty, all architectures) limits the copy to the Linux images for the listed architectures.
Use the names from the image index, such as `amd64`, `arm64` or `arm`. `arm/v7` selects one variant, `arm` selects every variant.

!!! example
    ```yaml
    imageCopyArchitectures:
      - amd64
      - arm64
    ```

Things to keep in mind:

* Only the `native` image backend supports this option. k8s-image-swapper doesn't start with `imageBackend: skopeo` and `imageCopyArchitectures` set.
* The copy in the target registry only contains the listed architectures. A pod scheduled on a node with another architecture fails with `ImagePullBackOff`,
  so list every architecture your nodes run.
* The copied image index differs from the source, so its digest differs too.
* Images given by digest (`image@sha256:…`) are still copied with all architectures, because removing one would change the digest that pods pull.
* Images that have none of the listed architectures are copied with all of them, and a warning is logged.
* Images copied before the option was set keep all their architectures until they are copied again.

## ImageCopySignatures

Policy engines such as [Kyverno](https://kyverno.io/docs/policy-types/cluster-policy/verify-images/) verify image signatures at admission,
after k8s-image-swapper has swapped the image. They then look for the signature next to the copy in the target registry, where it is missing,
and reject the pod with `no matching signatures`.

The option `imageCopySignatures` (default: `false`) copies the [cosign](https://github.com/sigstore/cosign) signatures, attestations and SBOMs
of an image along with it, like `cosign copy` does. cosign stores them as images under the tags `sha256-<digest>.sig`, `.att` and `.sbom`
in the repository of the image, and k8s-image-swapper copies whichever of those tags exist, unchanged, to the same tags in the target repository.

!!! example
    ```yaml
    imageCopySignatures: true
    imageCopyPolicy: immediate
    ```

Things to keep in mind:

* Signatures are bound to the image digest, so they are only copied when the copy has the digest of the source.
  With `imageCopyArchitectures`, a multi-architecture image given by tag gets a digest of its own and its signatures are not copied (a warning is logged).
* Signatures are copied together with the image. Images copied before the option was set get their signatures when they are copied again,
  e.g. when a moving tag changes. A signature added to an image after it was copied is not picked up until then.
* Signatures stored as OCI referrers, which cosign 3 does by default with its bundle format, are not copied yet. Only the tag-based format is.
* With `imageCopyPolicy: delayed`, a pod can reach the policy engine before its signature is copied. Use `immediate` or `force` so the copy finishes first.
* Each signature that exists costs one more manifest pull from the source registry. Checking whether one exists uses `HEAD` requests,
  which Docker Hub doesn't count as pulls.
* ECR repositories with immutable tags reject an updated signature tag, for example after an image was signed again.
* Copying does not verify signatures. Use `imageVerification` to copy only signed images.

## ImageVerification

By default k8s-image-swapper copies any image a pod asks for. The option `imageVerification` (default: off) checks the
signatures of an image before it is copied, so only images you trust end up in the target registry.
It uses the same configuration files as skopeo, podman and CRI-O:

* `policyFile`: a [containers-policy.json](https://github.com/podman-container-tools/container-libs/blob/main/image/docs/containers-policy.json.5.md)
  file that says which images are accepted, e.g. only images signed with a given cosign key, or keyless with Fulcio.
* `registriesDir`: a [containers-registries.d](https://github.com/podman-container-tools/container-libs/blob/main/image/docs/containers-registries.d.5.md)
  directory that says where signatures are stored. For cosign signatures, set `use-sigstore-attachments: true`.
  Without it, defaults to `/etc/containers/registries.d`, which the image doesn't have, so cosign signatures are not found.

!!! example
    ```yaml
    imageVerification:
      policyFile: /etc/k8s-image-swapper/verify/policy.json
      registriesDir: /etc/k8s-image-swapper/verify/registries.d
    ```

    `/etc/k8s-image-swapper/verify/policy.json` copies images from `ghcr.io/my-org` only when they are signed with
    the cosign key `cosign.pub`, rejects other `ghcr.io` images, and copies images from every other registry as before:
    ```json
    {
      "default": [{"type": "insecureAcceptAnything"}],
      "transports": {
        "docker": {
          "ghcr.io": [{"type": "reject"}],
          "ghcr.io/my-org": [{
            "type": "sigstoreSigned",
            "keyPath": "/etc/k8s-image-swapper/verify/cosign.pub",
            "signedIdentity": {"type": "matchRepository"}
          }]
        }
      }
    }
    ```

    `/etc/k8s-image-swapper/verify/registries.d/default.yaml` reads cosign signatures on every registry:
    ```yaml
    default-docker:
      use-sigstore-attachments: true
    ```

Mount the files into the pod, for example from a ConfigMap. k8s-image-swapper reads them at startup and doesn't start
if the policy can't be read or parsed, so restart it after changing them.

What happens to an image that fails verification:

* It is not copied, and the error `Source image rejected` is logged with the reason.
* With `imageSwapPolicy: exists` (the default) the pod keeps its original image and pulls it from the source registry.
  k8s-image-swapper doesn't reject pods. To block unsigned images, use a policy engine such as
  [Kyverno](https://kyverno.io/docs/policy-types/cluster-policy/verify-images/) or the
  [Sigstore policy-controller](https://docs.sigstore.dev/policy-controller/overview/) as well,
  together with `imageCopySignatures` so they find the signatures next to the copy.
* With `imageSwapPolicy: always` the pod is swapped to an image that doesn't exist and fails with `ImagePullBackOff`.

Things to keep in mind:

* cosign records the repository, not the tag, in its signatures. Use `"signedIdentity": {"type": "matchRepository"}`
  as in the example. The default, `matchRepoDigestOrExact`, rejects cosign signatures for images given by tag.
  A signature then vouches for the repository, so a signed image can't be swapped for an unsigned one, but one signed image of the repository can stand in for another.
* Each image of a multi-architecture image is verified on its own, with the signatures of its own digest.
  An image signed only at the index (`cosign sign` without `--recursive`) is rejected. Sign with `cosign sign --recursive`.
* Only tag-based cosign signatures (`sha256-<digest>.sig`) are read. Signatures stored as OCI referrers, which cosign 3 writes by default with its bundle format, are not found yet.
* Images that were copied before are not checked again, unless a moving tag changes (see `imageRefreshInterval`).
* Signatures are read to verify the image only and are not written to the target registry. `imageCopySignatures` copies them.
* Both image backends support this option.

## Cache

k8s-image-swapper remembers that an image exists in the target registry so it doesn't have to ask the registry on every pod admission.
If an image is removed from the target registry while it is still cached (for example by an ECR lifecycle policy or an Artifact Registry cleanup policy),
k8s-image-swapper keeps swapping to the missing image and does not copy it again until the entry expires or the pod restarts.
Pods then fail with `ImagePullBackOff`.

* `cache.ttl` (default: `24h`): how long an image lookup is cached. Set to `0s` to disable the cache and check the registry on every admission.
* `cache.jitter` (default: `3h`): the maximum random duration added to `cache.ttl` for each entry, so entries don't all expire at the same time.

Each entry lives for `cache.ttl` plus a random duration between `0` and `cache.jitter`.

If you use a cleanup policy on the target registry, lower `cache.ttl` or disable the cache.
The TTL bounds how long pods can fail after an image is deleted, at the cost of more lookups against the target registry.

!!! example
    ```yaml
    # Cache lookups for 1 hour, with up to 10 minutes of jitter
    cache:
      ttl: 1h
      jitter: 10m
    ```

!!! example
    ```yaml
    # Disable the cache
    cache:
      ttl: 0s
    ```

## Self-healing

`selfHealing` (default: off) repairs pods that can't pull a swapped image because it is gone from the target registry,
for example after a cleanup policy deleted it while k8s-image-swapper still had it cached.

!!! note
    Self-healing is off by default while it is new. It is planned to become the default once it has been confirmed working in real clusters.
    If you try it, please share how it went in [issue #843](https://github.com/estahn/k8s-image-swapper/issues/843).

When it is on, k8s-image-swapper watches all pods. If a container waits with `ErrImagePull` or `ImagePullBackOff`
on an image in the target registry, k8s-image-swapper drops the image from its cache and copies it again from the original source,
using the pod's image pull secrets. The kubelet keeps retrying the pull, so the pod starts on its next attempt without a restart.
If the image turns out to be in the target registry after all (for example the pull failed for another reason), nothing is copied.

* `selfHealing.enabled` (default: `false`): turn the pod watcher on.
* `selfHealing.cooldown` (default: `5m`): the minimum time between two copies of the same image, so a pull that keeps failing doesn't cause a copy loop.

Images are not healed when `imageCopyPolicy` is `none` or their source registry is in `imageCopySkipRegistries`, because k8s-image-swapper doesn't copy them.
If you run several replicas, each one reacts; the copy checks the target registry first, so the image is pushed once.

!!! example
    ```yaml
    selfHealing:
      enabled: true
      cooldown: 5m
    ```

Self-healing needs permission to list and watch pods in all namespaces.
The Helm chart adds it when `config.selfHealing.enabled` is `true`. Without the chart, give the service account a rule like this in its ClusterRole:

```yaml
- apiGroups: [""]
  resources: ["pods"]
  verbs: ["get", "list", "watch"]
```

Self-healing works together with `cache`: the cache can stay long, because a deleted image is now noticed when a pod fails to pull it.


## Source

This section configures details about the image source.

### Registries

The option `source.registries` describes a list of registries to pull images from, using a specific configuration.

#### AWS

By providing configuration on AWS registries you can ask `k8s-image-swapper` to handle the authentication using the same credentials as for the target AWS registry.
This authentication method is the default way to get authorized by a private registry if the targeted Pod does not provide an `imagePullSecret`.

Registries are described with an AWS account ID and region, mostly to construct the ECR domain `[ACCOUNT_ID].dkr.ecr.[REGION].amazonaws.com`.

!!! example
    ```yaml
    source:
      registries:
        - type: aws
          aws:
            accountId: 123456789
            region: ap-southeast-2
        - type: aws
          aws:
            accountId: 234567890
            region: us-east-1
    ```

#### Generic

Any other registry that accepts a username and password, e.g. Harbor, Azure Container Registry or Quay, can be added as a `generic` source registry.
Its credentials are used to pull images from it when the Pod does not provide an `imagePullSecret` for it.

* `domain`: the registry host, with a port if needed, e.g. `registry.example.com:5000`. No scheme or path.
* `username` and `password`: the credentials. Leave both out for anonymous access.
* `passwordFile`: read the password from a file instead, e.g. a mounted Kubernetes secret.

!!! example
    ```yaml
    source:
      registries:
        - type: generic
          generic:
            domain: harbor.example.com
            username: robot$k8s-image-swapper
            passwordFile: /var/run/secrets/harbor/password
    ```

### Filters

Filters provide control over what pods will be processed.
By default, all pods will be processed.
If a condition matches, the pod will **NOT** be processed.

[JMESPath](https://jmespath.org/) is used as query language and allows flexible rules for most use-cases.

!!! info
    The data structure used for JMESPath is as follows:

    === "Structure"
        ```yaml
        obj:
          <Object Spec>
        container:
          <Container Spec>
        ```

    === "Example"
        ```yaml
        obj:
          metadata:
            name: static-web
            labels:
              role: myrole
          spec:
            containers:
              - name: web
                image: nginx
                ports:
                  - name: web
                    containerPort: 80
                    protocol: TCP
        container:
          name: web
          image: nginx
          ports:
            - name: web
              containerPort: 80
              protocol: TCP
        ```

Below you will find a list of common queries and/or ideas:

!!! tip "List of common queries/ideas"
    * Do not process if namespace equals `kube-system` (_Helm chart default_)
      ```yaml
      source:
        filters:
          - jmespath: "obj.metadata.namespace == 'kube-system'"
      ```
    *  Only process if namespace equals `playground`
       ```yaml
       source:
         filters:
           - jmespath: "obj.metadata.namespace != 'playground'"
       ```
    * Only process if namespace ends with `-dev`
      ```yaml
      source:
        filters:
          - jmespath: "ends_with(obj.metadata.namespace,'-dev')"
      ```
    * Do not process AWS ECR images
      ```yaml
      source:
        filters:
          - jmespath: "contains(container.image, '.dkr.ecr.') && contains(container.image, '.amazonaws.com')"
      ```

`k8s-image-swapper` will log the filter data and result in `debug` mode.
This can be used in conjunction with [JMESPath.org](https://jmespath.org/) which
has a live editor that can be used as a playground to experiment with more complex queries.

## Target

This section configures details about the image target.
The option `target` allows to specify which type of registry you set as your target (AWS, GCP...).
At the moment, `aws` and `gcp` are the only supported values.

### Repository creation

By default `k8s-image-swapper` creates a repository in the target registry before it copies an image there.
Set `target.createRepository` to `false` to turn this off, for example to let
[ECR repository creation templates](https://docs.aws.amazon.com/AmazonECR/latest/userguide/repository-creation-templates.html)
create repositories on push, or to only allow pushes to repositories that already exist.

!!! example
    ```yaml
    target:
      type: aws
      createRepository: false
      aws:
        accountId: 123456789
        region: ap-southeast-2
    ```

When repository creation is off:

* The target repository must already exist, or a creation template must match it, or the copy fails and is logged as an error.
  With the `exists` image swap policy the pod keeps using the original image in that case.
* The IAM role no longer needs `ecr:CreateRepository`, `ecr:SetRepositoryPolicy`, `ecr:PutLifecyclePolicy` or `ecr:TagResource`.
  It still needs the permissions to check for images and push them.
  If you rely on ECR creating repositories on push, check the AWS documentation for the permissions that requires.
* `target.aws.ecrOptions` (tags, image tag mutability, scan on push, encryption, `accessPolicy` and `lifecyclePolicy`) is not applied.
  Configure these in the creation template or on the existing repositories instead.

The option has no effect for `gcp`, which never creates repositories.

### AWS

The option `target.aws` holds details about the target registry storing the images.
The AWS Account ID and Region is primarily used to construct the ECR domain `[ACCOUNTID].dkr.ecr.[REGION].amazonaws.com`.

!!! example
    ```yaml
    target:
      type: aws
      aws:
        accountId: 123456789
        region: ap-southeast-2
        prefix: /cache
    ```

#### ECR Options

##### Tags

This provides a way to add custom tags to newly created repositories. This may be useful while looking at AWS costs.
It's a slice of `Key` and `Value`.

!!! example
    ```yaml
    target:
      type: aws
      aws:
        ecrOptions:
          tags:
            - key: cluster
              value: myCluster
    ```

### GCP

The option `target.gcp` holds details about the target registry storing the images.
The GCP location, projectId, and repositoryId are used to constrct the GCP Artifact Registry domain `[LOCATION]-docker.pkg.dev/[PROJECT_ID]/[REPOSITORY_ID]`.

!!! example
    ```yaml
    target:
      type: gcp
      gcp:
        location: us-central1
        projectId: gcp-project-123
        repositoryId: main
    ```

### Generic

The option `target.generic` mirrors images into any registry that implements the OCI distribution API and accepts a username and password.
The registry must create repositories on push, which most do; k8s-image-swapper does not create them.

* `domain`: the registry host, with a port if needed, e.g. `registry.example.com:5000`. No scheme or path.
* `username` and `password`: the credentials. Leave both out for anonymous access.
* `passwordFile`: read the password from a file instead, e.g. a mounted Kubernetes secret. Use either `password` or `passwordFile`.
* `insecureSkipTLSVerify` (default: `false`): do not verify the registry's TLS certificate. Only use this for testing.

Pods pull the swapped images from the target registry with their own credentials, so make sure they can, e.g. with an `imagePullSecret`.

!!! example
    ```yaml
    target:
      type: generic
      generic:
        domain: harbor.example.com
        username: robot$k8s-image-swapper
        passwordFile: /var/run/secrets/harbor/password
    ```
