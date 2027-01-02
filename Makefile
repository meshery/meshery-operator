# VERSION is the OLM bundle's CSV version, and it must stay in lockstep with
# the committed bundle (`meshery-operator.v0.1.0` / `version: 0.1.0` in
# bundle/manifests/meshery-operator.clusterserviceversion.yaml). A stale default
# is not inert: a bare `make bundle` regenerates the CSV at whatever this says,
# so a lower value silently rewrites the bundle backwards and collapses the
# upgrade graph OLM orders by (`replaces: meshery-operator.v0.0.1`,
# `olm.skipRange: '>=0.0.1 <0.1.0'`) onto a CSV that replaces itself.
#
# Bumping it is part of regenerating the bundle at a new version - raise this
# default, then set `replaces` to the previous CSV and widen `olm.skipRange`
# (bundle/REGENERATION.md). It is distinct from OPERATOR_RELEASE_VERSION below,
# which is the published *manager image* the bundle installs.
#
# A one-off render can still override it without editing here:
# - as an arg of the bundle target (e.g make bundle VERSION=0.2.0)
# - via the environment (e.g export VERSION=0.2.0)
VERSION ?= 0.1.0

# Keep ENVTEST_K8S_VERSION aligned with the k8s.io/* libraries in go.mod (v0.35.x).
ENVTEST_K8S_VERSION = 1.35.0
# CHANNELS define the bundle channels used in the bundle.
# Add a new line here if you would like to change its default config. (E.g CHANNELS = "candidate,fast,stable")
# To re-generate a bundle for other specific channels without changing the standard setup, you can:
# - use the CHANNELS as arg of the bundle target (e.g make bundle CHANNELS=candidate,fast,stable)
# - use environment variables to overwrite this value (e.g export CHANNELS="candidate,fast,stable")
ifneq ($(origin CHANNELS), undefined)
BUNDLE_CHANNELS := --channels=$(CHANNELS)
endif
# DEFAULT_CHANNEL defines the default channel used in the bundle.
# Add a new line here if you would like to change its default config. (E.g DEFAULT_CHANNEL = "stable")
# To re-generate a bundle for any other default channel without changing the default setup, you can:
# - use the DEFAULT_CHANNEL as arg of the bundle target (e.g make bundle DEFAULT_CHANNEL=stable)
# - use environment variables to overwrite this value (e.g export DEFAULT_CHANNEL="stable")
ifneq ($(origin DEFAULT_CHANNEL), undefined)
BUNDLE_DEFAULT_CHANNEL := --default-channel=$(DEFAULT_CHANNEL)
endif
BUNDLE_METADATA_OPTS ?= $(BUNDLE_CHANNELS) $(BUNDLE_DEFAULT_CHANNEL)

# IMAGE_TAG_BASE defines the docker.io namespace and part of the image name for remote images.
# This variable is used to construct full image tags for bundle and catalog images.
#
# For example, running 'make bundle-build bundle-push catalog-build catalog-push' will build and push both
# meshery/meshery-operator-bundle:$VERSION and meshery/meshery-operator-catalog:$VERSION.
IMAGE_TAG_BASE ?= meshery/meshery-operator

# BUNDLE_IMG defines the image:tag used for the bundle.
# You can use it as an arg. (E.g make bundle-build BUNDLE_IMG=<some-registry>/<project-name-bundle>:<tag>)
BUNDLE_IMG ?= $(IMAGE_TAG_BASE)-bundle:$(VERSION)

# BUNDLE_GEN_FLAGS are the flags passed to the operator-sdk generate bundle command
BUNDLE_GEN_FLAGS ?= -q --overwrite --version $(VERSION) $(BUNDLE_METADATA_OPTS)

# USE_IMAGE_DIGESTS defines if images are resolved via tags or digests
# You can enable this value if you would like to use SHA Based Digests
# To enable set flag to true
USE_IMAGE_DIGESTS ?= false
ifeq ($(USE_IMAGE_DIGESTS), true)
	BUNDLE_GEN_FLAGS += --use-image-digests
endif

# OPERATOR_RELEASE_VERSION is the published manager release that the rendered
# install artifacts pin to: config/manager (image + newTag), the flat
# config/manifests/default.yaml mesheryctl fetches, and the OLM bundle CSV.
#
# It is NOT hand-edited: hack/stamp-operator-version.sh advances it (and every
# artifact derived from it) and .github/workflows/stamp-release.yml runs that
# script on every published release, so master always names an image that
# exists. Never set this to a moving channel tag - `stable-latest` re-points
# under running clusters, which is exactly how a months-old chart ended up
# pulling a manager build it could not run (docs/release-process.md).
OPERATOR_RELEASE_VERSION ?= 1.0.7

# RELEASE_IMG is the published, immutable manager image the rendered artifacts
# name. `make bundle` must stamp exactly this into the CSV, which is why IMG
# defaults to it - but the push targets refuse it (see require-explicit-img):
# pushing it would overwrite a released image with a local build, mutating the
# immutability every pinned artifact depends on.
RELEASE_IMG := $(IMAGE_TAG_BASE):$(OPERATOR_RELEASE_VERSION)

# Image URL to use all building/pushing image targets. Overridden freely for
# local builds (make docker-build IMG=me/meshery-operator:dev); the default is
# the pinned release because `make bundle` stamps it into the bundle CSV.
IMG ?= $(RELEASE_IMG)

# Get the currently used golang install path (in GOPATH/bin, unless GOBIN is set)
ifeq (,$(shell go env GOBIN))
GOBIN=$(shell go env GOPATH)/bin
else
GOBIN=$(shell go env GOBIN)
endif

# Setting SHELL to bash allows bash commands to be executed by recipes.
# Options are set to exit when a recipe line exits non-zero or a piped command fails.
SHELL = /usr/bin/env bash -o pipefail
.SHELLFLAGS = -ec

.PHONY: all
all: build ## Default target: build the manager binary.

##@ General

# The help target prints out all targets with their descriptions organized
# beneath their categories. The categories are represented by '##@' and the
# target descriptions by '##'. The awk commands is responsible for reading the
# entire set of makefiles included in this invocation, looking for lines of the
# file as xyz: ## something, and then pretty-format the target and help. Then,
# if there's a line with ##@ something, that gets pretty-printed as a category.
# More info on the usage of ANSI control characters for terminal formatting:
# https://en.wikipedia.org/wiki/ANSI_escape_code#SGR_parameters
# More info on the awk command:
# http://linuxcommand.org/lc3_adv_awk.php

.PHONY: help
help: ## Display this help.
	@awk 'BEGIN {FS = ":.*##"; printf "\nUsage:\n  make \033[36m<target>\033[0m\n"} /^[a-zA-Z_0-9-]+:.*?##/ { printf "  \033[36m%-15s\033[0m %s\n", $$1, $$2 } /^##@/ { printf "\n\033[1m%s\033[0m\n", substr($$0, 5) } ' $(MAKEFILE_LIST)

##@ Development

.PHONY: manifests
manifests: controller-gen ## Generate WebhookConfiguration, ClusterRole and CustomResourceDefinition objects.
	"$(CONTROLLER_GEN)" rbac:roleName=operator-role crd webhook paths="./..." output:crd:artifacts:config=config/crd/bases

.PHONY: generate
generate: controller-gen ## Generate code containing DeepCopy, DeepCopyInto, and DeepCopyObject method implementations.
	"$(CONTROLLER_GEN)" object:headerFile="hack/boilerplate.go.txt" paths="./..."

.PHONY: crds
crds: manifests kustomize ## Render distributable CRD bundles into dist/ (plain + webhook-conversion variants).
	mkdir -p dist
	{ echo '# Code generated by "make crds" from config/crd/bases. DO NOT EDIT.'; \
	  echo '# Conversion strategy: None (apiextensions default). Correct while the v1alpha1 and'; \
	  echo '# v1alpha2 schemas are field-identical; see docs/development.md.'; \
	  for f in config/crd/bases/*.yaml; do echo "---"; cat $$f; done; } > dist/crds.yaml
	{ echo '# Code generated by "make crds" (kustomize build config/crd). DO NOT EDIT.'; \
	  echo '# Conversion is wired to the webhook Service meshery-webhook-service in namespace'; \
	  echo '# meshery with cert-manager CA injection; requires the operator webhook and cert-manager.'; \
	  "$(KUSTOMIZE)" build config/crd; } > dist/crds-webhook-conversion.yaml

# Pinned NATS Helm chart version. Bump deliberately; `make nats-manifests` then
# regenerates the vendored manifests and the drift gate keeps them in sync.
NATS_CHART_VERSION ?= 2.15.4

.PHONY: nats-manifests
nats-manifests: ## Re-render the vendored NATS server manifests from the official chart. Requires the helm CLI (a build/dev tool only - NOT a runtime/go.mod dependency); the operator embeds and SSA-applies the rendered output.
	helm repo add nats https://nats-io.github.io/k8s/helm/charts/ >/dev/null 2>&1 || true
	helm repo update nats >/dev/null
	@printf '%s\n' \
		'# Code generated by "make nats-manifests" (helm template nats/nats --version $(NATS_CHART_VERSION)). DO NOT EDIT.' \
		'# To change: edit pkg/broker/chart/values.yaml (or bump NATS_CHART_VERSION) and re-run make nats-manifests.' \
		> pkg/broker/manifests/nats.gen.yaml
	helm template meshery-nats nats/nats --version $(NATS_CHART_VERSION) \
		--namespace meshery --skip-tests -f pkg/broker/chart/values.yaml \
		>> pkg/broker/manifests/nats.gen.yaml

.PHONY: operator-manifest
operator-manifest: manifests kustomize ## Re-render config/manifests/default.yaml (the flat operator install manifest mesheryctl fetches over HTTP) from config/default.
	@printf '%s\n' \
		'# Code generated by "make operator-manifest" (kustomize build config/default). DO NOT EDIT.' \
		'# Flat, self-contained operator install manifest fetched over HTTP by mesheryctl' \
		'# (OperatorURL in meshery/meshery -> config/manifests/default.yaml on master). Meshery' \
		'# Server installs the operator via its Helm chart, not this file.' \
		'# To change: edit the config/ kustomize tree, then re-run make operator-manifest. A CI' \
		'# drift gate keeps this file in sync with config/default.' \
		> config/manifests/default.yaml
	"$(KUSTOMIZE)" build config/default >> config/manifests/default.yaml

.PHONY: stamp-release
stamp-release: ## Pin every rendered artifact to a published operator release: make stamp-release OPERATOR_RELEASE_VERSION=1.0.5. Run by .github/workflows/stamp-release.yml on publish.
	./hack/stamp-operator-version.sh "$(OPERATOR_RELEASE_VERSION)"

.PHONY: fmt
fmt: ## Run go fmt against code.
	go fmt ./...

.PHONY: vet
vet: ## Run go vet against code.
	go vet ./...

# Run go lint against code
.PHONY: lint
lint: golangci-lint ## Run golangci-lint linter.
	"$(GOLANGCI_LINT)" run -c .golangci.yml ./...

.PHONY: lint-fix
lint-fix: golangci-lint ## Run golangci-lint linter and perform fixes.
	"$(GOLANGCI_LINT)" run -c .golangci.yml --fix ./...

.PHONY: tidy
tidy: ## Run go mod tidy against code.
	go mod tidy

.PHONY: error
error: ## Analyze MeshKit error codes (read-only); writes errorutil_*.json to ./helpers.
	go run github.com/meshery/meshkit/cmd/errorutil -d . analyze -i ./helpers -o ./helpers

.PHONY: error-util
error-util: ## Assign/update MeshKit error codes and regenerate the error reference export.
	go run github.com/meshery/meshkit/cmd/errorutil -d . update -i ./helpers -o ./helpers

.PHONY: test
test: manifests generate fmt vet test-env ## Run tests.
	$(ENVTEST_ENV) go test --short ./... -race -coverprofile=coverage.txt -covermode=atomic

##@ Build

.PHONY: build
# build, run and the Dockerfile compile the ./cmd PACKAGE, never the file
# cmd/main.go: naming a file compiles that file alone, so any helper beside it
# (cmd/webhook.go, cmd/error.go) is an undefined symbol.
build: generate fmt vet manifests ## Build manager binary.
	go build -o bin/manager ./cmd

.PHONY: run
run: manifests generate fmt vet ## Run a controller from your host (conversion webhooks off unless a serving cert is present; see docs/architecture.md).
	go run ./cmd

# If you wish built the manager image targeting other platforms you can use the --platform flag.
# (i.e. docker build --platform linux/arm64 ). However, you must enable docker buildKit for it.
# More info: https://docs.docker.com/develop/develop-images/build_enhancements/
.PHONY: docker-build
docker-build: test ## Build docker image with the manager.
	docker build -t ${IMG} .

# Guards the two targets that publish to a registry. The release image is built
# and pushed by .github/workflows/multi-platform.yml on release publish; a hand
# push over that tag is never intended and would break every artifact pinned to
# it.
.PHONY: require-explicit-img
require-explicit-img:
	@if [ "$(IMG)" = "$(RELEASE_IMG)" ]; then \
		echo "error: refusing to push $(IMG) - that is the published release image, which is immutable." >&2 ;\
		echo "       The release image is published by the multi-platform release workflow, not by hand." >&2 ;\
		echo "       Pass an explicit target, e.g. make docker-push IMG=<registry>/<repo>:<tag>" >&2 ;\
		exit 1 ;\
	fi

.PHONY: docker-push
docker-push: require-explicit-img ## Push docker image with the manager. Requires an explicit IMG (the release tag is refused).
	docker push ${IMG}

# PLATFORMS defines the target platforms for  the manager image be build to provide support to multiple
# architectures. (i.e. make docker-buildx IMG=myregistry/mypoperator:0.0.1). To use this option you need to:
# - able to use docker buildx . More info: https://docs.docker.com/build/buildx/
# - have enable BuildKit, More info: https://docs.docker.com/develop/develop-images/build_enhancements/
# - be able to push the image for your registry (i.e. if you do not inform a valid value via IMG=<myregistry/image:<tag>> than the export will fail)
# To properly provided solutions that supports more than one platform you should use this option.
PLATFORMS ?= linux/arm64,linux/amd64
.PHONY: docker-buildx
docker-buildx: require-explicit-img test ## Build and push docker image for the manager for cross-platform support. Requires an explicit IMG (the release tag is refused).
	# copy existing Dockerfile and insert --platform=${BUILDPLATFORM} into Dockerfile.cross, and preserve the original Dockerfile
	docker buildx create --name project-v3-builder --use
	docker buildx build --push --platform=$(PLATFORMS) --tag ${IMG} -f Dockerfile .
	docker buildx rm project-v3-builder

##@ Deployment

ifndef ignore-not-found
  ignore-not-found = false
endif

.PHONY: install
install: manifests kustomize ## Install CRDs into the K8s cluster specified in ~/.kube/config.
	"$(KUSTOMIZE)" build config/crd | kubectl apply -f -

.PHONY: uninstall
uninstall: manifests kustomize ## Uninstall CRDs from the K8s cluster specified in ~/.kube/config. Call with ignore-not-found=true to ignore resource not found errors during deletion.
	"$(KUSTOMIZE)" build config/crd | kubectl delete --ignore-not-found=$(ignore-not-found) -f -

# checkout-path makes $(1), a tool path that counts from the checkout root
# (KUSTOMIZE=bin/kustomize, say), absolute for a recipe that runs it after
# changing directory. kustomize edit works only on the kustomization in its
# working directory, so deploy and bundle run it from config/manager, where the
# relative path no longer names the file. Only an absolute path starts with /,
# so the first word decides even when the path contains a space, which
# $(abspath) would split. A name with no slash is left alone: the shell looks
# it up on PATH, from any directory, as it does in the recipes run from the
# checkout root and in integration-tests/main.sh. KUSTOMIZE is not overridden
# with the result: an override stops make exporting a command-line KUSTOMIZE
# to recipes, and integration-tests/main.sh reads it from there.
checkout-path = $(if $(filter /%,$(firstword $(1))),$(1),$(if $(findstring /,$(1)),$(CURDIR)/$(1),$(1)))

.PHONY: deploy
deploy: manifests kustomize ## Deploy controller to the K8s cluster specified in ~/.kube/config.
	cd config/manager && "$(call checkout-path,$(KUSTOMIZE))" edit set image meshery/meshery-operator=${IMG}
	"$(KUSTOMIZE)" build config/default | kubectl apply -f -

.PHONY: undeploy
undeploy: kustomize ## Undeploy controller from the K8s cluster specified in ~/.kube/config. Call with ignore-not-found=true to ignore resource not found errors during deletion.
	"$(KUSTOMIZE)" build config/default | kubectl delete --ignore-not-found=$(ignore-not-found) -f -

##@ Build Dependencies

## Location to install dependencies to.
# A checkout path may contain a space (a folder under macOS "Application
# Support", say). Every recipe therefore double-quotes this path and each tool
# path built from it, and none of them is ever a make target or prerequisite:
# make splits those lists on whitespace, and quoting does not stop it. The
# install targets below are phony and create this directory themselves.
LOCALBIN ?= $(shell pwd)/bin

## Tool Binaries
KUSTOMIZE ?= $(LOCALBIN)/kustomize
CONTROLLER_GEN ?= $(LOCALBIN)/controller-gen
GOLANGCI_LINT ?= $(LOCALBIN)/golangci-lint
SETUP_ENVTEST ?= $(LOCALBIN)/setup-envtest
OPERATOR_SDK ?= $(LOCALBIN)/operator-sdk

## Tool Versions
KUSTOMIZE_VERSION ?= v5.8.1
CONTROLLER_TOOLS_VERSION ?= v0.23.0
GOLANGCI_LINT_VERSION ?= v2.15.0
SETUP_ENVTEST_VERSION ?= v0.24.1
OPERATOR_SDK_VERSION ?= v1.42.3

# go-install-versioned installs a Go-based tool at a pinned version into bin/,
# re-installing when the on-disk binary reports a different version. The plain
# binary path (no version suffix) is kept so consumers like
# integration-tests/main.sh can reference $(LOCALBIN)/<tool> directly.
# A tool path overridden to somewhere outside LOCALBIN (KUSTOMIZE=..., say) is
# the developer's own binary: go install can only write into LOCALBIN, so the
# macro must never delete or replace it. It is used as supplied, with a note
# when it does not report the pinned version. It must be a regular file, since
# test -x alone passes a directory (a searchable one). "Inside LOCALBIN"
# compares the tool's directory with LOCALBIN as pwd -P resolves both, so a
# relative, ./ or symlinked spelling of bin/ still installs and pins, while
# bin/../tool is outside. $(abspath) is not used because it splits a path
# containing a space; CDPATH is unset because cd prints the directory it found
# through it.
# $(1)=binary path  $(2)=version string  $(3)=`go install` package@version
# $(4)=version-probe command, its binary path double-quoted by the caller
define go-install-versioned
@{ \
set -e ;\
unset CDPATH ;\
mkdir -p "$(LOCALBIN)" ;\
bindir=$$(cd "$(LOCALBIN)" && pwd -P) ;\
tooldir=$$(cd "$$(dirname "$(1)")" 2>/dev/null && pwd -P) || tooldir= ;\
if [ "$$tooldir" = "$$bindir" ]; then \
	if [ ! -x "$(1)" ] || ! $(4) 2>/dev/null | grep -qF "$(patsubst v%,%,$(2))"; then \
		echo "Installing $(3)" ;\
		rm -f "$(1)" ;\
		for attempt in 1 2 3; do \
			if GOBIN="$(LOCALBIN)" go install $(3); then break; fi ;\
			echo "go install $(3) failed (attempt $$attempt/3); retrying..." ;\
			sleep $$((attempt * 10)) ;\
		done ;\
		test -x "$(1)" ;\
	fi ;\
else \
	if [ ! -f "$(1)" ] || [ ! -x "$(1)" ]; then \
		echo "$(1) is outside $(LOCALBIN) and is not an executable file; fix the override, or unset it to install $(3)" >&2 ;\
		exit 1 ;\
	fi ;\
	$(4) 2>/dev/null | grep -qF "$(patsubst v%,%,$(2))" || \
		echo "Using $(1) as supplied; it does not report the pinned $(2)" ;\
fi ;\
}
endef

.PHONY: kustomize
kustomize: ## Download kustomize locally if necessary.
	$(call go-install-versioned,$(KUSTOMIZE),$(KUSTOMIZE_VERSION),sigs.k8s.io/kustomize/kustomize/v5@$(KUSTOMIZE_VERSION),"$(KUSTOMIZE)" version)

.PHONY: controller-gen
controller-gen: ## Download controller-gen locally if necessary.
	$(call go-install-versioned,$(CONTROLLER_GEN),$(CONTROLLER_TOOLS_VERSION),sigs.k8s.io/controller-tools/cmd/controller-gen@$(CONTROLLER_TOOLS_VERSION),"$(CONTROLLER_GEN)" --version)

.PHONY: golangci-lint
golangci-lint: ## Download golangci-lint locally if necessary.
	$(call go-install-versioned,$(GOLANGCI_LINT),$(GOLANGCI_LINT_VERSION),github.com/golangci/golangci-lint/v2/cmd/golangci-lint@$(GOLANGCI_LINT_VERSION),"$(GOLANGCI_LINT)" version)

.PHONY: setup-envtest
setup-envtest: ## Download setup-envtest locally if necessary.
	$(call go-install-versioned,$(SETUP_ENVTEST),$(SETUP_ENVTEST_VERSION),sigs.k8s.io/controller-runtime/tools/setup-envtest@$(SETUP_ENVTEST_VERSION),"$(SETUP_ENVTEST)" version)

.PHONY: bundle
bundle: manifests kustomize operator-sdk ## Generate bundle manifests and metadata, then validate generated files.
	"$(OPERATOR_SDK)" generate kustomize manifests -q
	cd config/manager && "$(call checkout-path,$(KUSTOMIZE))" edit set image meshery/meshery-operator=$(IMG)
	"$(KUSTOMIZE)" build config/manifests | "$(OPERATOR_SDK)" generate bundle $(BUNDLE_GEN_FLAGS)
	"$(OPERATOR_SDK)" bundle validate ./bundle

.PHONY: operator-sdk
operator-sdk: ## Download operator-sdk locally (bin/) for the current OS/ARCH if necessary.
	@{ \
	set -e ;\
	unset CDPATH ;\
	mkdir -p "$(LOCALBIN)" ;\
	bindir=$$(cd "$(LOCALBIN)" && pwd -P) ;\
	sdkdir=$$(cd "$$(dirname "$(OPERATOR_SDK)")" 2>/dev/null && pwd -P) || sdkdir= ;\
	if [ "$$sdkdir" = "$$bindir" ]; then \
		if [ ! -x "$(OPERATOR_SDK)" ] || ! "$(OPERATOR_SDK)" version 2>/dev/null | grep -qwF "$(OPERATOR_SDK_VERSION)"; then \
			if [ -d "$(OPERATOR_SDK)" ]; then \
				echo "$(OPERATOR_SDK) is a directory; remove it to install operator-sdk $(OPERATOR_SDK_VERSION)" >&2 ;\
				exit 1 ;\
			fi ;\
			echo "Installing operator-sdk $(OPERATOR_SDK_VERSION)" ;\
			download= ;\
			trap '[ -z "$$download" ] || rm -f "$$download"' EXIT ;\
			trap 'exit 130' INT ;\
			trap 'exit 129' HUP ;\
			trap 'exit 143' TERM ;\
			download=$$(mktemp "$(OPERATOR_SDK).download.XXXXXX") ;\
			curl -fsSLo "$$download" "https://github.com/operator-framework/operator-sdk/releases/download/$(OPERATOR_SDK_VERSION)/operator-sdk_$$(go env GOOS)_$$(go env GOARCH)" ;\
			chmod 755 "$$download" ;\
			mv -f "$$download" "$(OPERATOR_SDK)" ;\
		fi ;\
	else \
		if [ ! -f "$(OPERATOR_SDK)" ] || [ ! -x "$(OPERATOR_SDK)" ]; then \
			echo "$(OPERATOR_SDK) is outside $(LOCALBIN) and is not an executable file; fix the override, or unset it to install operator-sdk $(OPERATOR_SDK_VERSION)" >&2 ;\
			exit 1 ;\
		fi ;\
		"$(OPERATOR_SDK)" version 2>/dev/null | grep -qwF "$(OPERATOR_SDK_VERSION)" || \
			echo "Using $(OPERATOR_SDK) as supplied; it does not report the pinned $(OPERATOR_SDK_VERSION)" ;\
	fi ;\
	}

.PHONY: bundle-build
bundle-build: ## Build the bundle image.
	docker build -f bundle.Dockerfile -t $(BUNDLE_IMG) .

.PHONY: bundle-push
bundle-push: ## Push the bundle image.
	$(MAKE) docker-push IMG=$(BUNDLE_IMG)

.PHONY: opm
OPM = ./bin/opm
OPM_VERSION ?= v1.72.0
opm: ## Download opm locally if necessary.
ifeq (,$(wildcard $(OPM)))
ifeq (,$(shell which opm 2>/dev/null))
	@{ \
	set -e ;\
	mkdir -p $(dir $(OPM)) ;\
	OS=$(shell go env GOOS) && ARCH=$(shell go env GOARCH) && \
	curl -sSLo $(OPM) https://github.com/operator-framework/operator-registry/releases/download/$(OPM_VERSION)/$${OS}-$${ARCH}-opm ;\
	chmod +x $(OPM) ;\
	}
else
OPM = $(shell which opm)
endif
endif

# A comma-separated list of bundle images (e.g. make catalog-build BUNDLE_IMGS=example.com/operator-bundle:v0.1.0,example.com/operator-bundle:v0.2.0).
# These images MUST exist in a registry and be pull-able.
BUNDLE_IMGS ?= $(BUNDLE_IMG)

# The image tag given to the resulting catalog image (e.g. make catalog-build CATALOG_IMG=example.com/operator-catalog:v0.2.0).
CATALOG_IMG ?= $(IMAGE_TAG_BASE)-catalog:v$(VERSION)

# Set CATALOG_BASE_IMG to an existing catalog image tag to add $BUNDLE_IMGS to that image.
ifneq ($(origin CATALOG_BASE_IMG), undefined)
FROM_INDEX_OPT := --from-index $(CATALOG_BASE_IMG)
endif

# Build a catalog image by adding bundle images to an empty catalog using the operator package manager tool, 'opm'.
# This recipe invokes 'opm' in 'semver' bundle add mode. For more information on add modes, see:
# https://github.com/operator-framework/community-operators/blob/7f1438c/docs/packaging-operator.md#updating-your-existing-operator
.PHONY: catalog-build
catalog-build: opm ## Build a catalog image.
	$(OPM) index add --container-tool docker --mode semver --tag $(CATALOG_IMG) --bundles $(BUNDLE_IMGS) $(FROM_INDEX_OPT)

# Push the catalog image.
.PHONY: catalog-push
catalog-push: ## Push a catalog image.
	$(MAKE) docker-push IMG=$(CATALOG_IMG)

# coverage takes test's prerequisites so both measure the same generated code:
# the envtest suites load the CRDs in config/crd/bases, which manifests rewrites.
.PHONY: coverage
coverage: manifests generate fmt vet test-env ## Run tests and write an HTML coverage report to cover.html.
	$(ENVTEST_ENV) go test -v ./... -coverprofile cover.out
	go tool cover -html=cover.out -o cover.html

KIND ?= $(LOCALBIN)/kind
KIND_VERSION ?= v0.32.0
# A KIND outside LOCALBIN (KIND=/usr/local/bin/kind, say) is the developer's own
# binary: it is used as supplied, with a note when it does not report
# KIND_VERSION, and never downloaded over. Only a path inside LOCALBIN is
# downloaded and kept at the pin. "Inside LOCALBIN" compares kind's directory
# with LOCALBIN as pwd -P resolves both, so a relative, ./ or symlinked spelling
# of bin/ still installs and pins, while bin/../kind is outside. $(abspath) is
# not used because it splits a path containing a space; CDPATH is unset because
# cd prints the directory it found through it.
# Inside LOCALBIN, the download goes to a temporary file beside KIND and is
# moved over KIND only once curl has finished. curl -o "$(KIND)" would write
# through a KIND that is a symlink into the developer's file it points to, and
# a transfer cut off partway or interrupted would leave a partial binary where
# the older kind was. mv replaces the link itself, and rename is atomic within
# one directory. mktemp creates the temporary file under a name nobody can
# know in advance: under a predictable name such as KIND.<pid>, a symlink
# already there would have curl and chmod write through it and mv install the
# link as KIND. It creates the file with mode 600, hence chmod 755 rather than
# +x. The EXIT trap removes the temporary file when a step fails or make is
# interrupted; every trap is set before mktemp runs so that no moment is left
# where the file exists and nothing removes it. The INT, HUP and TERM traps
# turn those signals into an exit, which runs the EXIT trap: bash run by make
# skips it when Ctrl-C ends the recipe under bash 3.2 (macOS's /bin/bash), and
# when TERM reaches make's whole process group under bash 3.2 and 5.3, leaving
# the partial download behind. HUP, from a closed terminal, is trapped the same
# way. A directory at KIND (or a link to one) is refused, since mv would move
# the download into it. set -e is for GNU make 3.81 (macOS's /usr/bin/make),
# which ignores .SHELLFLAGS above: without it, a transfer cut off partway would
# still be moved into place and the recipe would succeed.
.PHONY: kind
kind: ## Download kind locally (bin/) for the current OS/ARCH if necessary.
	@{ \
	set -e ;\
	unset CDPATH ;\
	mkdir -p "$(LOCALBIN)" ;\
	bindir=$$(cd "$(LOCALBIN)" && pwd -P) ;\
	kinddir=$$(cd "$$(dirname "$(KIND)")" 2>/dev/null && pwd -P) || kinddir= ;\
	if [ "$$kinddir" = "$$bindir" ]; then \
		if [ ! -x "$(KIND)" ] || ! "$(KIND)" version 2>/dev/null | grep -qF "$(patsubst v%,%,$(KIND_VERSION))"; then \
			if [ -d "$(KIND)" ]; then \
				echo "$(KIND) is a directory; remove it to install kind $(KIND_VERSION)" >&2 ;\
				exit 1 ;\
			fi ;\
			echo "Installing kind $(KIND_VERSION)" ;\
			download= ;\
			trap '[ -z "$$download" ] || rm -f "$$download"' EXIT ;\
			trap 'exit 130' INT ;\
			trap 'exit 129' HUP ;\
			trap 'exit 143' TERM ;\
			download=$$(mktemp "$(KIND).download.XXXXXX") ;\
			curl -fsSLo "$$download" https://kind.sigs.k8s.io/dl/$(KIND_VERSION)/kind-$(shell go env GOOS)-$(shell go env GOARCH) ;\
			chmod 755 "$$download" ;\
			mv -f "$$download" "$(KIND)" ;\
		fi ;\
	else \
		if [ ! -f "$(KIND)" ] || [ ! -x "$(KIND)" ]; then \
			echo "$(KIND) is outside $(LOCALBIN) and is not an executable file; fix the override, or unset it to install kind $(KIND_VERSION)" >&2 ;\
			exit 1 ;\
		fi ;\
		"$(KIND)" version 2>/dev/null | grep -qF "$(patsubst v%,%,$(KIND_VERSION))" || \
			echo "Using $(KIND) as supplied; it does not report the pinned $(KIND_VERSION)" ;\
	fi ;\
	}

.PHONY: test-env
test-env: setup-envtest ## Provision the envtest control-plane binaries used by `make test` and `make coverage`.
	"$(SETUP_ENVTEST)" use $(ENVTEST_K8S_VERSION) --bin-dir "$(LOCALBIN)"

# ENVTEST_ENV prefixes every go test run that includes the envtest suites in
# controllers/ and pkg/broker/. Without KUBEBUILDER_ASSETS, envtest looks for
# kube-apiserver and etcd in /usr/local/kubebuilder/bin, which a fresh machine
# does not have, so each suite fails in BeforeSuite.
ENVTEST_ENV = KUBEBUILDER_ASSETS="$$("$(SETUP_ENVTEST)" use $(ENVTEST_K8S_VERSION) --bin-dir "$(LOCALBIN)" -p path)"

##@ Integration Tests

.PHONY: integration-tests-check-dependencies
integration-tests-check-dependencies: ## Check integration-test dependencies are present (docker, kind, kubectl).
	./integration-tests/main.sh check_dependencies

.PHONY: integration-tests-setup
integration-tests-setup: ## Set up integration tests (create kind cluster, build and deploy the operator).
	./integration-tests/main.sh setup

.PHONY: integration-tests-cleanup
integration-tests-cleanup: ## Clean up integration tests (stop the cluster, remove the operator image).
	./integration-tests/main.sh cleanup

.PHONY: integration-tests-run
integration-tests-run: ## Verify workloads and namespace teardown on the disposable test cluster.
	./integration-tests/main.sh assert
ifneq ($(REUSE_CLUSTER),1)
	./integration-tests/main.sh assert-namespace-deletion
endif

.PHONY: integration-tests-setup-debug-output
integration-tests-setup-debug-output: ## Dump cluster state to help debug integration tests.
	./integration-tests/main.sh debug

.PHONY: integration-tests
integration-tests: integration-tests-setup integration-tests-run integration-tests-cleanup ## Run the full integration-test cycle (setup, run, cleanup).

.PHONY: e2e-dev
e2e-dev: ## Fast local e2e loop: reuse the kind cluster, rebuild/reload the operator, re-assert.
	REUSE_CLUSTER=1 ./integration-tests/main.sh setup
	./integration-tests/main.sh assert
