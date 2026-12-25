# Testing

The operator is tested in three tiers. The unit and envtest tiers run in CI on
every PR and gate merges; the kind e2e tier validates the full lifecycle. The
release-time scripts in `hack/` and the Makefile's tool targets are covered
separately - see [Release scripts](#release-scripts-hack) and
[Makefile tool targets](#makefile-tool-targets).

## 1. Unit (fast, no cluster)

Table tests for the resource builders (`pkg/broker`, `pkg/meshsync`) and pure
helpers. No control plane required: the `-skip` below leaves out `TestAPIs`,
the entry point of `pkg/broker`'s envtest suite (tier 2), which fails without
`KUBEBUILDER_ASSETS`. `pkg/meshsync` also checks the rendered
install manifest (`config/manifests/default.yaml`) against the MeshSync
ServiceAccount contract: the env var, ServiceAccount, read-only ClusterRole and
binding must agree, and the operator's role must stay wildcard-free.

```bash
go test ./pkg/... -skip '^TestAPIs$'
```

## 2. Integration (`envtest`)

Ginkgo/Gomega suites in `controllers/` and `pkg/broker/` reconcile against a real
`kube-apiserver` + `etcd` started by [`envtest`](https://book.kubebuilder.io/reference/envtest.html).
There is **no kubelet**, so Pods never actually run - tests that need health or
endpoint behavior drive workload `.status` explicitly via the status subresource.

```bash
make test      # resolves KUBEBUILDER_ASSETS via setup-envtest, then runs unit + envtest
make coverage  # make test's generation steps and suites with -v, then an HTML report in cover.html
```

Both targets download the control-plane binaries for `ENVTEST_K8S_VERSION` into
`./bin` and export `KUBEBUILDER_ASSETS` automatically - no hard-coded,
arch-specific asset path, so they work on arm64/macOS and amd64/Linux alike. A
bare `go test` of `controllers/` or `pkg/broker/` without `KUBEBUILDER_ASSETS`
fails in `BeforeSuite`, because envtest then looks in `/usr/local/kubebuilder/bin`.

Because envtest has no kubelet, any test resource you create must still be valid
to the apiserver. For example, a `StatefulSet`/`Deployment` pod template must
declare at least one container, or the apiserver rejects it with a `422`.

Controller regression tests also distinguish one-minute migration polling from
five-second deletion confirmation. Environment tests accept equivalent required
Secret selectors while rejecting changed endpoints and authentication sources;
envtest verifies explicit `optional: false` survives an API-server round trip
and stored reordered/duplicate broker variables are rejected. Retry tests also
cover readiness dropping after deletion starts, partial deletion and cleanup
failure/condition recovery.

## 3. End-to-end (kind)

`integration-tests/main.sh` builds the manager image, loads it into a
[kind](https://kind.sigs.k8s.io) cluster, deploys the operator via
`config/default`, applies the `Broker`/`MeshSync` samples, and asserts that the
broker StatefulSet and meshsync Deployment become ready and that the Broker CR
`status.endpoint` is populated. It also checks that MeshSync runs as
`meshery-meshsync`, can read cluster-scoped kinds and CRDs but write nothing
(`kubectl auth can-i --as`), that the operator's ServiceAccount gained no reads,
and that MeshSync logged no `forbidden` errors.

```bash
make integration-tests          # full cycle: setup, assert, cleanup
BROKER_UPGRADE_FIXTURE=1 make integration-tests  # seed and verify legacy Broker child cleanup
# or step by step:
make integration-tests-setup
make integration-tests-run
make integration-tests-cleanup
```

By default, `make integration-tests-run` stops the operator and deletes the
operator namespace, leaving the kind cluster in place. To repeat the test, run
`make integration-tests-cleanup`, then `make integration-tests-setup`, then
`make integration-tests-run`. To keep the workloads available for debugging,
use `REUSE_CLUSTER=1 make integration-tests-run` to skip namespace teardown.

### Fast local iteration (build → deploy → test → repeat)

```bash
make e2e-dev                    # reuse the kind cluster, rebuild + reload +
                                # restart the operator, re-run all assertions
```

Environment knobs (all optional):

| Variable | Effect |
|----------|--------|
| `REUSE_CLUSTER=1` | Keep the existing kind cluster; reload images and restart the workloads instead of recreating everything. |
| `MESHSYNC_VERSION=<tag>` | Pin the MeshSync CR to `meshery/meshsync:<tag>`. Point it at a locally built tag to test cross-repo meshsync changes end-to-end before they are published (locally present images are side-loaded, not pulled). |
| `NO_CACHE=1` | Force a cold operator image build (layer cache is used by default). |
| `KIND_NODE_IMAGE=<image>` | Pin the kind node (Kubernetes) version; CI pins this explicitly. |
| `CERT_MANAGER_VERSION=<ver>` | Override the pinned cert-manager release used for the conversion webhook. |

The harness pre-loads the workload images into the kind node so pod startup is
not gated on first-time image pulls, and it uses portable shell (works on GNU
and BSD/macOS). Beyond workload readiness, the assertions verify the contract
that matters: `BROKER_URL` carries no literal credential (token flows through a
`secretKeyRef`), and MeshSync holds a **live client connection on the NATS
server** (checked via the broker's `connz` monitoring endpoint) - deployments
being Available proves nothing about broker connectivity.

The optional Broker upgrade fixture creates the previous generation's
StatefulSet and LoadBalancer Service with the sample Broker's controlling owner
UID and legacy labels. It verifies their deletion, preservation of current
resources and an owned ConfigMap outside the cleanup scope, the cleanup Event,
and MeshSync connectivity after cleanup. It exercises legacy child migration,
not an upgrade of every historical chart/image combination. A kind cluster can
verify the Service disappears, but cannot demonstrate cloud LoadBalancer
deprovisioning.

> The current e2e harness is bash-on-kind with a single Service-type path. A
> richer matrix (ClusterIP/NodePort/LoadBalancer, networking reconfiguration,
> conversion/upgrade, finalizer cleanup, leader election) and CI promotion are
> delivered in WS-7 (#789).

## Release scripts (`hack/`)

The release-time shell scripts are covered by ordinary Go tests in the same
directory, so they run under `go test ./...`, `make test`, and CI without a
separate shell harness.

```bash
go test ./hack/...
```

`make lint` covers this code too. `hack` used to sit in `.golangci.yml`'s excluded
paths, which was harmless while the directory held only shell scripts and
`boilerplate.go.txt`, but would have left every line of Go added here
unlinted - so the exclusion is gone. `gosec`'s path-and-subprocess rules
(`G204`, `G301`, `G302`, `G304`, `G306`, `G703`) are excluded for **`hack`'s own
test files only** (`^hack/.*_test\.go$`): copying a fixture tree into
`t.TempDir()` and shelling out to the real script, and running the real
Makefile with stand-in tools under `t.TempDir()`, is what these harnesses are
for.
The scope is deliberately not a bare `_test.go` - that matches every suite in the
repo and would quietly stop `gosec` reporting these rules in `controllers/`,
`api/` and `pkg/` as well. Those suites, and all shipped code, still fail the
build on the same patterns.

`hack/sync_downstream_test.go` drives `hack/sync-downstream.sh` against
`hack/testdata/meshery/` - a verbatim copy of `meshery/meshery` master's
`install/kubernetes/helm` chart tree - and asserts that a single stamp pass
leaves no file still advertising the previous release, that a subchart's own
`version` is untouched, that a second pass changes nothing (for a plain release
and for a prerelease, whose `-` is also the shields.io badge separator), that a
final release stamped over a candidate leaves no trace of it, that the vendored
archive is repackaged whenever the chart's content changed *and* whenever that
archive is missing or `Chart.lock` names another version (each of those two
repair clauses isolated by a case that keeps the content settled, so only the
artifact state can decide), that a subchart directory the parent does not
declare - and a declared dependency the walk cannot reach - both fail the sync,
that a stamp pattern which stops matching fails loudly instead of silently, and
that a version which is not bare semver - a moving channel tag - is refused
before any file is touched. The set of files and why it is the set:
[release-process.md § The stamped chart file
set](release-process.md#the-stamped-chart-file-set).

The tests need `bash` and `perl` (present on every supported dev platform and on
the CI runners) but neither `helm` nor a network: the script resolves helm
through a `HELM_BIN` override that the tests point at a stub, which records the
invocation instead of packaging anything. That keeps the re-vendor decision
asserted rather than avoided.

**Refresh the fixture from `meshery/meshery` master when the chart's shape
changes** - a stale fixture proves the stamp against files that no longer exist,
which is the failure these tests are here to prevent. The fixture holds every
non-template file under `install/kubernetes/helm/meshery-operator/`, a rule
chosen to be independent of what the stamp happens to touch; the exact file list
and refresh command are in
[`hack/testdata/meshery/README.md`](../hack/testdata/meshery/README.md).

## Image build workflow

`hack/sync_downstream_test.go` also reads `.github/workflows/multi-platform.yml`.
It runs the "Identify Release Values" script for a tag and for a master push, and
asserts that a tag build takes its version from the tag that triggered it. It
also asserts that the metadata and build steps both use the checked-out commit.
It builds and pushes nothing.

## Makefile tool targets

`hack/sync_downstream_test.go` also runs two tool targets, and the two
recipes that run a tool after changing directory, against the real Makefile,
with `LOCALBIN` and the tool's own variable pointed into a temporary directory
under names that have a space. They drop an enclosing make's
`MAKEFLAGS`, so an option such as `make -i test` cannot change how each case's
make runs, and they pass their own pinned version, so a pin bump never touches
them. They need `make` and `go` but no network.

- **`make kind`** runs from a temporary directory that stands in for a
  checkout, with a `curl` stand-in first on `PATH` that records each call. The
  tests assert that a `KIND` outside `LOCALBIN` is used as supplied (a note when
  it reports another version, an error when it is not an executable file, never
  a download), that a missing or older kind inside `LOCALBIN` is downloaded at
  the pin, to a file other than `kind` in `LOCALBIN`, which make creates before
  `curl` writes to it and which then replaces `kind` with mode 755, that a
  relative, `./` or symlinked spelling of `LOCALBIN` counts as inside while a
  path through `LOCALBIN/..` counts as outside, that a `LOCALBIN/kind` symlink
  is replaced without writing to the file it points to, that a failed download
  (a 404, or a transfer cut off partway) fails the target and keeps the older
  kind with no partial file left in `LOCALBIN`, and that a directory at
  `LOCALBIN/kind` fails the target untouched.
- **`make kustomize`** covers the `go-install-versioned` macro behind every Go
  tool install target (`kustomize`, `controller-gen`, `golangci-lint`,
  `setup-envtest`), with a `go` stand-in first on `PATH` that records each
  `go install` and installs nothing. The tests assert that a `KUSTOMIZE` outside
  `LOCALBIN` is used as supplied and never deleted or installed over (a note
  when it reports another version, silence at the pin, and the same when the
  path is spelled through `LOCALBIN/..`), and that a missing file, a file
  without the execute bit and a directory each fail with a message naming the
  path.
- **`make deploy`** and **`make bundle`** run from a temporary directory that
  stands in for a checkout and holds only `config/manager`, with `kustomize`
  and `controller-gen` stand-ins in it and `kubectl`, `operator-sdk` and `go`
  stand-ins first on `PATH`, so they need no cluster and no `operator-sdk`. A
  `kustomize` stand-in, also on `PATH`, records the directory and arguments of
  each call. The tests assert that a relative `KUSTOMIZE` (`bin/kustomize`, or
  a path outside `bin/` with a space), an absolute one and a bare `kustomize`
  looked up on `PATH` each run `kustomize edit set image` in `config/manager`,
  then `kustomize build` from the checkout root. The bare-name case skips the
  install check with `-o kustomize`, since that check reads a bare name as a
  file in the checkout root.

## Conventions

- After changing API types or `+kubebuilder` markers, run `make manifests
  generate` and commit the result; CI fails if the generated output is stale.
- New behavior gets a test case in the existing suite for the affected package
  rather than a brand-new test file.
