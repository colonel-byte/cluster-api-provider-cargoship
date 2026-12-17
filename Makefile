# Copyright 2026 colonel-byte
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#     http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

# Make for the targets the ecosystem names, mage for the generators behind them.
#
# Every Cluster API provider is driven by `make generate`, `make manifests` and
# `make release-manifests`; the contributing guide, the provider implementers' documentation and
# clusterctl's own release tooling all assume those targets exist, so they stay here. A generator
# with real logic in it lives in magefiles/ instead, in Go, where it can be tested -- and this
# Makefile calls it. See docs/agent/choice-makefile-not-mage.md.

SHELL := /usr/bin/env bash
.SHELLFLAGS := -euo pipefail -c
.DEFAULT_GOAL := help

# Tool versions are pinned in go.mod as tool dependencies, so Renovate owns them and
# `go tool` resolves them without a network fetch at build time. See
# docs/agent/choice-tool-dependencies.md.
CONTROLLER_GEN := go tool controller-gen
KUSTOMIZE := go tool kustomize
ENVTEST := go tool setup-envtest
# mage is pinned the same way, so `make docs` needs nothing installed. It compiles magefiles/
# itself, which is why the generators there can be ordinary Go packages with tests.
MAGE := go tool mage

# golangci-lint is deliberately NOT a tool dependency. Adding it to go.mod drags k8s.io/* up to a
# patch release that wants structured-merge-diff/v7 while cluster-api pins v6, and the module
# stops building. It is run through the pre-commit hooks instead, which is also how
# colonel-byte/cargoship runs it. See docs/agent/choice-tool-dependencies.md.

ENVTEST_K8S_VERSION ?= 1.34.x
RELEASE_DIR ?= out
TAG ?= dev
REGISTRY ?= ghcr.io/colonel-byte

BOOTSTRAP_IMG := $(REGISTRY)/cluster-api-cargoship-bootstrap-controller:$(TAG)
CONTROLPLANE_IMG := $(REGISTRY)/cluster-api-cargoship-controlplane-controller:$(TAG)

##@ General

.PHONY: help
help: ## Show this help.
	@awk 'BEGIN {FS = ":.*##"} /^[a-zA-Z_0-9-]+:.*?##/ { printf "  \033[36m%-22s\033[0m %s\n", $$1, $$2 } /^##@/ { printf "\n\033[1m%s\033[0m\n", substr($$0, 5) }' $(MAKEFILE_LIST)

##@ Generate

.PHONY: generate
generate: generate-deepcopy manifests schemas docs ## Run every generator.

.PHONY: generate-deepcopy
generate-deepcopy: ## Regenerate zz_generated.deepcopy.go.
	$(CONTROLLER_GEN) object:headerFile=hack/boilerplate.go.txt \
		paths=./bootstrap/api/... paths=./controlplane/api/...

.PHONY: docs
docs: ## Write the book's landing page and its table of contents.
	# Three pages are generated: index.md is README.md and security.md is .github/SECURITY.md,
	# each copied in from outside docs/ with its links rewritten, and SUMMARY.md is built from
	# whatever pages are on disk, because a page that is added and not listed there is simply
	# missing from the book and mdBook does not say so. The reasoning for each is on the
	# functions in magefiles/pkg/gen/docs.
	$(MAGE) generate:document

.PHONY: manifests
manifests: ## Regenerate the CRDs and RBAC roles.
	$(CONTROLLER_GEN) crd rbac:roleName=manager-role paths=./bootstrap/... \
		output:crd:artifacts:config=bootstrap/config/crd/bases \
		output:rbac:artifacts:config=bootstrap/config/rbac
	$(CONTROLLER_GEN) crd rbac:roleName=manager-role paths=./controlplane/... \
		output:crd:artifacts:config=controlplane/config/crd/bases \
		output:rbac:artifacts:config=controlplane/config/rbac

.PHONY: schemas
schemas: manifests ## Extract each CRD's openAPIV3Schema into schema/ as JSON Schema.
	$(MAGE) generate:jsonSchema

.PHONY: vendor
vendor: ## Re-vendor dependencies. Use this, not `go mod vendor` directly.
	go mod vendor
	$(MAGE) generate:osvOverrides

.PHONY: vendor-osv
vendor-osv: ## Rewrite the vendored osv-scanner.toml overrides without re-vendoring.
	# `go mod vendor` copies every file that sits in the directory of a package this module
	# imports, which for three dependencies means a requirements.txt pinning their own Python
	# test or docs tooling. Nothing here installs them, but osv-scanner walks the whole tree and
	# scores what it finds there against this repository. The generated overrides tell it to skip
	# that ecosystem, and they have to sit beside each manifest because that is the only place
	# osv-scanner reads configuration from. Separate from `vendor` because
	# .github/workflows/fix-vendor-osv.yaml runs this against a tree it must not re-vendor.
	$(MAGE) generate:osvOverrides

.PHONY: verify-vendor
verify-vendor: ## Fail if an override is missing or a new non-Go manifest is uncovered.
	$(MAGE) generate:verifyOSVOverrides

##@ Test

.PHONY: test
test: ## Run the unit tests.
	go test -race -coverprofile=cover.out ./...

# Cluster API's own core CRDs, which the envtest API server needs in order to hold Clusters and
# Machines. Build output, so it lives under out/ and `make clean` takes it away.
CAPI_CRD_DIR := $(RELEASE_DIR)/envtest-crds

.PHONY: envtest-crds
envtest-crds: ## Generate the Cluster API CRDs the envtest API server needs.
	# Generated from the vendored types rather than copied out of the cluster-api module, whose
	# config/crd directory `go mod vendor` drops: it keeps the Go files a build needs and nothing
	# else. Generating has two advantages over reaching into the module cache for them -- it needs
	# no network and no cache, which is the same reason the tree is vendored at all, and the
	# schemas the tests run against are the ones the vendored types actually describe.
	$(CONTROLLER_GEN) crd paths=./vendor/sigs.k8s.io/cluster-api/api/core/v1beta2/... \
		output:crd:artifacts:config=$(CAPI_CRD_DIR)

.PHONY: test-envtest
test-envtest: envtest-crds ## Run the tests that need a real API server.
	# Absolute, because a test binary runs with its own package directory as the working
	# directory and would resolve a relative path against that.
	CAPI_CRD_DIR="$(abspath $(CAPI_CRD_DIR))" \
	KUBEBUILDER_ASSETS="$$($(ENVTEST) use $(ENVTEST_K8S_VERSION) -p path)" \
		go test -race -tags=envtest ./...

.PHONY: lint
lint: ## Run go vet. golangci-lint comes from the pre-commit hooks, not from go.mod.
	go vet ./...

.PHONY: check-tables
check-tables: ## Fail if a Markdown table is not padded the way AGENTS.md requires.
	# A check, not a formatter: the padding is part of the content, so a tool that rewrote it
	# would reflow a table in a commit that was about something else. This prints the expected
	# form of each line and leaves the writing to a person.
	$(MAGE) check:tables

# Scoped to the paths the generators write, not the whole tree. A bare `git diff` here would
# fail on any uncommitted edit and report it as "generated files are out of date", which sends
# the reader to the wrong place.
GENERATED_PATHS := \
	'**/zz_generated.deepcopy.go' \
	bootstrap/config \
	controlplane/config \
	schema \
	docs/index.md \
	docs/security.md \
	docs/SUMMARY.md

.PHONY: verify
verify: generate ## Fail if a generator would change a checked-in file.
	@if ! git diff --exit-code --quiet -- $(GENERATED_PATHS); then \
		echo "generated files are out of date; run 'make generate' and commit the result"; \
		git diff --stat -- $(GENERATED_PATHS); \
		exit 1; \
	fi

##@ Build

.PHONY: build
build: ## Build both manager binaries.
	go build -o bin/bootstrap-manager ./bootstrap/cmd/manager
	go build -o bin/controlplane-manager ./controlplane/cmd/manager

.PHONY: docker-build
docker-build: ## Build both controller images.
	# The binaries go to dist/<os>/<arch>/ and the build context is dist/, because the Dockerfile
	# copies from ${TARGETPLATFORM}/${MANAGER} -- which is how goreleaser lays its docker context
	# out, so this builds the same image the release does. Getting it wrong fails with
	# `"/linux/amd64/<manager>": not found`, which names the path and not the mistake.
	mkdir -p dist/linux/amd64
	CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -o dist/linux/amd64/bootstrap-manager ./bootstrap/cmd/manager
	CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -o dist/linux/amd64/controlplane-manager ./controlplane/cmd/manager
	docker build -f containers/manager/Dockerfile --build-arg MANAGER=bootstrap-manager -t $(BOOTSTRAP_IMG) dist
	docker build -f containers/manager/Dockerfile --build-arg MANAGER=controlplane-manager -t $(CONTROLPLANE_IMG) dist

##@ Release

.PHONY: release-manifests
release-manifests: manifests ## Render the component manifests clusterctl installs.
	rm -rf $(RELEASE_DIR)
	mkdir -p $(RELEASE_DIR)
	cd bootstrap/config/manager    && $(KUSTOMIZE) edit set image controller=$(BOOTSTRAP_IMG)
	cd controlplane/config/manager && $(KUSTOMIZE) edit set image controller=$(CONTROLPLANE_IMG)
	$(KUSTOMIZE) build bootstrap/config/default    > $(RELEASE_DIR)/bootstrap-components.yaml
	$(KUSTOMIZE) build controlplane/config/default > $(RELEASE_DIR)/control-plane-components.yaml
	cp metadata.yaml $(RELEASE_DIR)/metadata.yaml

.PHONY: oci-artifact
oci-artifact: release-manifests ## Pack the component manifests into an OCI artifact for the Cluster API Operator.
	# The third way the operator can install a provider, after a release page and ConfigMaps, and
	# the one an air gap with a registry wants. A layout directory rather than a push: the registry
	# this is destined for is usually on the other side of the air gap from the machine that builds
	# it, so filling it is `oras cp --from-oci-layout` on the inside. See
	# docs/guides/rancher-turtles.md.
	$(MAGE) generate:ociArtifact $(RELEASE_DIR) $(TAG)
	# Tarred from inside the layout rather than from above it: `--from-oci-layout` on a tar looks
	# for oci-layout and index.json at the root of the archive, and a one-directory prefix makes it
	# report the layout as invalid.
	tar -C $(RELEASE_DIR)/oci -cf $(RELEASE_DIR)/cargoship-capi-providers-$(TAG).oci.tar .

# The version the Zarf package pins, read back out of zarf.yaml so that `make zarf-package`
# builds the component manifests at the tag the package's images already name. Overriding TAG
# here would produce a package whose manifests and images disagree, which is why the target
# does not take one.
ZARF_VERSION := $(shell sed -n 's/^  version: \([^ ]*\).*/\1/p' zarf.yaml)

# Optional, and empty for an ordinary local build: ZARF_ARCH builds for an architecture other than
# this host's, and a COSIGN_KEY in the environment signs the package with it. Both exist for the
# release workflow, which builds one package per architecture and signs each.
#
# The passphrase is referenced as a shell variable rather than expanded by make, because make
# echoes every recipe line it runs and a passphrase spliced into one would be echoed with it.
ZARF_ARCH ?=
ZARF_CREATE_FLAGS := $(if $(ZARF_ARCH),--architecture $(ZARF_ARCH))
ZARF_CREATE_FLAGS += $(if $(COSIGN_KEY),--signing-key env://COSIGN_KEY --signing-key-pass "$$COSIGN_PASS")

.PHONY: zarf-package
zarf-package: ## Build the air-gapped Zarf package. Needs the release's images to be published.
	$(MAKE) release-manifests TAG=$(ZARF_VERSION)
	# The three files the rancher-turtle-artifacts component's ConfigMaps embed, staged beside the
	# kustomizations that name them. Copied here rather than written by release-manifests, which
	# runs at whatever TAG its caller passes -- `dev` from a bare run, `smoke` in install-smoke,
	# the release version under goreleaser -- and would leave a ConfigMap named for one version
	# holding components built for another. Only this target pins TAG, so only this target stages
	# them. Not cleaned first: every one is overwritten on the way through, and a file that stops
	# being written is one the kustomization still names, which fails the build rather than
	# packaging something stale.
	cp $(RELEASE_DIR)/bootstrap-components.yaml     manifest/turtle/bootstrap/
	cp $(RELEASE_DIR)/control-plane-components.yaml manifest/turtle/control-plane/
	cp $(RELEASE_DIR)/metadata.yaml                 manifest/turtle/bootstrap/
	cp $(RELEASE_DIR)/metadata.yaml                 manifest/turtle/control-plane/
	zarf package create . --confirm --output $(RELEASE_DIR) $(ZARF_CREATE_FLAGS)

# A package of this tree rather than of a release: the images are built here and read out of the
# local Docker daemon, so nothing has to be published first. zarf.yaml cannot be pointed at them
# with --set -- see docs/agent/choice-zarf-package.md -- so the package is created from a copy
# under out/, with the version and both controller tags rewritten and `source: daemon` added
# beside each. Without that key zarf resolves every image against a registry and never looks at
# the daemon.
DEV_VERSION ?= $(ZARF_VERSION)-dev
ZARF_DEV_DIR := $(RELEASE_DIR)/zarf-dev

.PHONY: zarf-package-dev
zarf-package-dev: ## Build the Zarf package from this tree's own images, with no published release.
	$(MAKE) docker-build release-manifests TAG=$(DEV_VERSION)
	# release-manifests rewrote the image tag in both through `kustomize edit set image`, and a
	# dev tag is not something to commit. Here rather than last, so a failed create restores too.
	git restore bootstrap/config/manager/kustomization.yaml controlplane/config/manager/kustomization.yaml
	cp $(RELEASE_DIR)/bootstrap-components.yaml     manifest/turtle/bootstrap/
	cp $(RELEASE_DIR)/control-plane-components.yaml manifest/turtle/control-plane/
	cp $(RELEASE_DIR)/metadata.yaml                 manifest/turtle/bootstrap/
	cp $(RELEASE_DIR)/metadata.yaml                 manifest/turtle/control-plane/
	rm -rf $(ZARF_DEV_DIR)
	mkdir -p $(ZARF_DEV_DIR)/out
	cp -r manifest $(ZARF_DEV_DIR)/
	cp $(RELEASE_DIR)/*-components.yaml $(ZARF_DEV_DIR)/out/
	# shortcut: the turtle OCI artifact image stays the published one, push a dev one with oras when
	# that install path needs testing from source.
	awk -v v=$(DEV_VERSION) \
		'/^  version:/ { print "  version: " v; next } \
		 /cluster-api-cargoship-[a-z]*-controller:/ { \
			sub(/:[^:\/ ]+( *#.*)?$$/, ":" v); print; \
			match($$0, /^ */); printf "%*s  source: daemon\n", RLENGTH, ""; next } \
		 { print }' zarf.yaml > $(ZARF_DEV_DIR)/zarf.yaml
	# Every controller image has to have been rewritten: one that was not is pulled from ghcr.io.
	test $$(grep -c 'source: daemon' $(ZARF_DEV_DIR)/zarf.yaml) -eq $$(grep -c -- '-controller:' zarf.yaml)
	zarf package create $(ZARF_DEV_DIR) --confirm --output $(RELEASE_DIR) $(ZARF_CREATE_FLAGS)

.PHONY: clean
clean: ## Remove build output.
	rm -rf bin dist $(RELEASE_DIR) cover.out
