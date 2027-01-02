# Development

## Prerequisites

- **Go** - the version in [`go.mod`](../go.mod) (`go-version-file` is used in CI).
- **Docker** - for building the manager image and running the kind e2e suite.
- **kubectl**, and a cluster for manual testing (Docker Desktop, kind, or minikube).

All other tooling (`controller-gen`, `kustomize`, `setup-envtest`, `kind`,
`golangci-lint`, `opm`) is installed on demand into `./bin` by the Makefile at
pinned versions - you do not need them on your `PATH`.

## Claude Code agent configuration

`.claude/` is split by ownership:

- **`.claude/settings.json`** is tracked and shared. It registers the hook scripts in
  `.claude/hooks/` - including the no-AI-attribution guard that
  [AGENTS.md](../AGENTS.md) advertises - so a fresh clone gets every guard with no
  further setup. Shared, repo-level agent configuration belongs here.
- **`.claude/settings.local.json`** is git-ignored per-developer state
  (`enabledMcpjsonServers`, `disabledMcpjsonServers`, `additionalDirectories`,
  `permissions`). Claude Code rewrites it on every session, so tracking it makes an
  unrelated branch dirty on each run and risks a truncated copy landing in someone
  else's PR. Never re-add it to git.

## Project layout

The project uses the Kubebuilder **`go.kubebuilder.io/v4`** layout (see
[`PROJECT`](../PROJECT)). The manager entrypoint is **`cmd/main.go`**. Both the
`Broker` and `MeshSync` resources are registered with a controller.

## Common Makefile targets

| Target | What it does |
|--------|--------------|
| `make manifests` | Regenerate CRDs and the RBAC `ClusterRole` from `+kubebuilder` markers via `controller-gen`. |
| `make generate` | Regenerate `zz_generated.deepcopy.go`. |
| `make build` | `go build` the `./cmd` package into `bin/manager`. |
| `make run` | Run the manager against your current kube-context. |
| `make test` | `manifests generate fmt vet` then unit + envtest with `KUBEBUILDER_ASSETS` resolved by `setup-envtest`. |
| `make coverage` | The same `manifests generate fmt vet` steps and suites as `make test`, with `-v`, then an HTML report in `cover.html`. |
| `make lint` / `make lint-fix` | Run `golangci-lint` (installed into `bin/`). |
| `make install` / `make deploy` | Apply the CRDs / full operator to the current cluster. |
| `make docker-build IMG=...` | Build the manager image. |
| `make bundle` | Regenerate and validate the OLM bundle (installs pinned `operator-sdk` into `./bin`). |
| `make integration-tests` | Full kind e2e cycle (setup, assert, cleanup). See [testing.md](testing.md). |

After changing API types or `+kubebuilder` markers, always run
`make manifests generate` and commit the regenerated output. CI enforces that the
generated manifests are not stale.

## Tool versions

Tool versions are pinned in the Makefile (`KUSTOMIZE_VERSION`,
`CONTROLLER_TOOLS_VERSION`, `SETUP_ENVTEST_VERSION`, `ENVTEST_K8S_VERSION`,
`KIND_VERSION`, `GOLANGCI_LINT_VERSION`, `OPM_VERSION`). The install targets are
version-aware: they reinstall a tool when the on-disk binary reports a different
version, so bumping a pin takes effect on the next `make`.

To use your own copy of a tool, point its variable outside `bin/`:
`KUSTOMIZE`, `CONTROLLER_GEN`, `GOLANGCI_LINT`, `SETUP_ENVTEST` or `KIND`, such
as `make deploy KUSTOMIZE=/usr/local/bin/kustomize` or
`make kind KIND=/usr/local/bin/kind`. The install target then checks that file
instead of installing over it, and never deletes or replaces it: it prints a
note when the file does not report the pinned version, and fails when the path
is not an executable file, such as a directory. Inside or outside is decided on
the resolved directory, not the path's text: `./bin/kind` or a path through a
symlink to `bin/` is still `bin/` and is kept at the pin, while `bin/../kind`
is outside. A relative path counts from the checkout root, also in
`make deploy` and `make bundle`, which run `kustomize edit` from
`config/manager`. Only `make kind` reads `KIND`; the e2e targets
(`make integration-tests`, `make e2e-dev`) run the kind on your `PATH`.

Inside `bin/`, `make kind` downloads to a temporary file there and moves it
over `bin/kind` only once the download is complete. A `bin/kind` that is a
symlink to a kind installed elsewhere is therefore replaced by the pinned kind,
and the file it pointed to is left alone. `mktemp` creates the temporary file
under a name nobody can know in advance, so no symlink placed in `bin/`
beforehand can redirect the download either. A failed, cut-off or interrupted
download fails the target and leaves the older `bin/kind` as it was. A
directory at `bin/kind` fails the target; remove it to install kind.

`ENVTEST_K8S_VERSION` is kept aligned with the `k8s.io/*` library minor version
in `go.mod` so the envtest control plane matches the compiled API surface.

## Paths with spaces

The Makefile works from a checkout whose path contains a space, such as a folder
under macOS `~/Library/Application Support`. Two rules keep it that way when you
add or edit a recipe:

- **Quote every path built from `LOCALBIN`** or a tool variable (`"$(KUSTOMIZE)"`,
  `GOBIN="$(LOCALBIN)"`, `--bin-dir "$(LOCALBIN)"`). The shell splits an unquoted
  one into two words.
- **Never name such a path as a make target or prerequisite.** Make splits target
  and prerequisite lists on whitespace, and quotes do not help there. The install
  targets are phony and create `bin/` themselves for this reason.

CI runs the `Unit tests` and `Generated manifests drift gate` jobs from a
checkout path containing a space, so breaking either rule in a target they run
(`manifests`, `generate`, `operator-manifest`, `test` and the tool installs
behind them) fails them. The `Unit tests` job also runs `make kind`,
`make kustomize`, and `make deploy` and `make bundle` with stand-in tools,
through the [Makefile tool target tests](testing.md#makefile-tool-targets) in
`hack/sync_downstream_test.go`. Other targets, such as `lint` and `crds`, are
not run from such a path in CI.

## Building and running locally

```bash
# Run the controllers from your machine against the current kube-context:
make install            # install the CRDs
make run                # run the manager locally

# Or build an image and deploy in-cluster:
make docker-build IMG=meshery/meshery-operator:dev
make deploy IMG=meshery/meshery-operator:dev
```

`make run` leaves `ENABLE_WEBHOOKS` unset and mounts no serving certificate,
so the manager logs `WARNING: conversion webhooks disabled` and runs without
them. `make install` applies the CRDs with conversion strategy `Webhook`, so
in that state the API server cannot serve a stored object as `v1alpha1` (the
non-storage version); `v1alpha2` works. Both controllers watch `v1alpha1`, so
they cannot reconcile a `Broker` or `MeshSync` then, although `/readyz`
reports the manager ready: it only shows that the process is up. To run the
controllers from your machine, install the CRDs without webhook conversion,
as the Helm chart ships them, instead of `make install`:

```bash
make manifests
kubectl apply -f config/crd/bases   # conversion strategy None
make run
```

Conversion itself needs the in-cluster deployment. `make install` points the
CRDs at the `meshery-webhook-service` Service in the `meshery` namespace, so
the API server sends conversion requests there, not to a manager on your
machine, even one started with `ENABLE_WEBHOOKS=true` and a certificate in
`${TMPDIR:-/tmp}/k8s-webhook-server/serving-certs/`. Test conversion with
`make deploy`, which also installs that Service and needs cert-manager for the
certificate. The full contract is in
[architecture.md](architecture.md#enable_webhooks).

The manager image is multi-stage and distroless (`gcr.io/distroless/static:nonroot`,
`CGO_ENABLED=0`, `TARGETOS`/`TARGETARCH`), so it builds for both amd64 and arm64.

## Release artifact propagation

The full release flow - what fires on publish, how CRDs/charts sync into
`meshery/meshery`, chart version streams, and the release checklist - is
documented in [release-process.md](release-process.md). The local tooling:

`make crds` renders the two distributable CRD bundle variants into `dist/`
(gitignored):

- **`dist/crds.yaml`** - plain `config/crd/bases` output; conversion strategy
  `None`. This is what the meshery-operator Helm chart ships. It is correct
  **only while the `v1alpha1` and `v1alpha2` schemas are field-identical**
  (the apiserver serves both versions from storage without field mapping).
  When the schemas diverge, the chart must move to webhook conversion - see
  the comment in `api/v1alpha1/conversion.go`.
- **`dist/crds-webhook-conversion.yaml`** - `kustomize build config/crd`; the
  same rendering the operator's own kustomize deployment applies. Conversion
  is wired to the `meshery-webhook-service` Service in the `meshery` namespace
  with cert-manager CA injection, so it requires both.

To dry-run the downstream sync locally against a `meshery/meshery` checkout:

```bash
make crds
hack/sync-downstream.sh ~/code/meshery 1.0.0   # bare version, no leading v
```

The script is idempotent; run it twice and the second run reports
`sync: no changes`.
