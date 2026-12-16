# Contributing

By participating to this project, you agree to abide our
[code of conduct](/CODE_OF_CONDUCT.md).

## Setup your machine

`k8s-image-swapper` is written in [Go](https://golang.org/).

Prerequisites:

- `make`
- [Go 1.16+](https://golang.org/doc/install)
- [golangci-lint](https://golangci-lint.run/usage/install/#local-installation)
- [Docker](https://www.docker.com/) (or [Podman](https://podman.io/))
- [kind](https://kind.sigs.k8s.io/)
- [pre-commit](https://pre-commit.com/) (optional)
- [ngrok](https://ngrok.com/) (optional)

Clone `k8s-image-swapper` anywhere:

```sh
git clone git@github.com:estahn/k8s-image-swapper.git
```

Install the build and lint dependencies:

```sh
make setup
```

Builds, tests and lint runs need the `containers_image_openpgp` build tag, so
go.podman.io/image uses its pure Go OpenPGP code instead of cgo and libgpgme.
The `make` targets set it; pass `-tags containers_image_openpgp` when you run
`go` yourself.

A good way of making sure everything is all right is running the test suite:

```sh
make test
```

## Test your change

You can create a branch for your changes and try to build from the source as you go:

```sh
make test
```

When you are satisfied with the changes, we suggest you run:

```sh
make fmt lint test
```

Which runs all the linters and tests.

### Tests against emulated AWS

The ECR client also has tests that run against [moto](https://github.com/getmoto/moto),
which emulates the ECR and STS APIs locally, so no AWS account or credentials are
needed. The image copy test runs with each image backend; its skopeo case needs
[skopeo](https://github.com/containers/skopeo) and is skipped without it. With Docker running:

```sh
make awsmock-up test-awsmock awsmock-down
```

If you already run moto elsewhere, point the tests at it:

```sh
AWS_ENDPOINT_URL=http://127.0.0.1:5000 go test -tags awsmock,containers_image_openpgp -run AWSMock ./pkg/registry/...
```

The tests refuse to run against a real `amazonaws.com` endpoint and ignore your
local AWS profile and credentials.

## Create a commit

Commit messages should be well formatted, and to make that "standardized", we
are using Conventional Commits.

You can follow the documentation on
[their website](https://www.conventionalcommits.org).

## Submit a pull request

Push your branch to your `k8s-image-swapper` fork and open a pull request against the
main branch.

## Releasing

Releases are cut from a `vX.Y.Z` tag by the
[release workflow](.github/workflows/release.yml), which runs GoReleaser in the
`release` environment, so every release waits for a maintainer's approval.

For a minor or major release:

1. Open a pull request that adds `docs/releases/vX.Y.Z.md` with the release
   notes: a one-line summary, then `### Changes` for what users notice and
   `### Under the hood` for the rest. Minor and major releases fail without it.
2. Merge it, then push the tag (`git tag vX.Y.Z && git push origin vX.Y.Z`) or
   run the workflow by hand with the version.
3. Approve the run.

Patch releases can follow the same steps, or skip the notes file and get
GoReleaser's changelog, grouped by commit type. On the 1st of each month the
workflow cuts the next patch release by itself if code, dependencies or the
image changed since the last tag. It skips the month if a `feat:` or breaking
change is waiting, since those need a hand-written release.

### Pre-releases

To let people try a release before it is final, release `vX.Y.Z-alpha.N`
(or `-beta.N`, `-rc.N`) the same way. Without its own
`docs/releases/vX.Y.Z-alpha.N.md`, a pre-release uses the notes of
`vX.Y.Z` with a pre-release warning on top. GitHub marks it as a pre-release,
and only the exact image tag (`X.Y.Z-alpha.N`) is pushed: `latest`, `X`, `X.Y`
and `X.Y.Z` stay on the last final release. The monthly patch release ignores
pre-releases.
