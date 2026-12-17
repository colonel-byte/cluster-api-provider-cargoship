# Tool versions live in `go.mod`, except golangci-lint

`controller-gen`, `kustomize` and `setup-envtest` are `tool` directives in `go.mod`. The `Makefile` calls them through `go tool`, so there is no version to pin in two places, Renovate owns the bumps, and a vendored checkout resolves them with no network access - which is the same property the rest of this repository has.

**`golangci-lint` is deliberately not one of them.** It runs from `.pre-commit-config.yaml`, which is also how `colonel-byte/cargoship` runs it.

## Why golangci-lint was kept out

A tool directive puts the tool's dependencies in the module's own graph. When this was decided, golangci-lint's graph pulled `k8s.io/*` up to a newer release than the rest of the module was on, and the two were not compatible:

```
k8s.io/apimachinery@v0.37.2 pkg/util/managedfields/internal/typeconverter.go:51:
  cannot use typeSchema.Types (variable of type []sigs.k8s.io/structured-merge-diff/v7/schema.TypeDef)
  as []sigs.k8s.io/structured-merge-diff/v6/schema.TypeDef value in struct literal
```

The `k8s.io/*` modules then in `go.mod` were built against `structured-merge-diff/v6`, and the newer ones golangci-lint dragged in were built against `v7`. With both in the graph, `k8s.io/kube-openapi` resolved to a version that handed `v7` types to a `v6` signature - so **the whole module stopped compiling**, including the two managers, and `go mod tidy` did not resolve it because tidy is what caused it.

The symptom is confusing enough to be worth writing down: the first thing that broke was `golangci-lint` itself, reporting a `typecheck` error against `pkg/manager/manager.go` with ten levels of nested "could not import". That reads like a problem with the file. It is not.

## That reason has lapsed, and the failure has not

cargoship v0.47.4 requires `k8s.io/apimachinery` and `k8s.io/client-go` v0.38.0, so the whole `k8s.io/*` line in `go.mod` moved to v0.38.0, which is built on `structured-merge-diff/v7` throughout. `v6` is no longer in `go.mod`, and the `exclude` that held `k8s.io/kube-openapi` back went with it. Adding golangci-lint v2.15.0 as a tool was tried on 2026-12-17 against that graph: `go build ./...` passed and no `k8s.io/*` version moved.

golangci-lint is still not a tool dependency, because nothing has been decided beyond the reason going away: `.pre-commit-config.yaml` is where `colonel-byte/cargoship` runs it too, and `scan-lint.yaml` reads its version from there. Moving it is now a choice rather than a breakage.

The clash itself is still one `go get` away. Any `k8s.io/*` module left a minor behind the others reproduces it: during the v0.38.0 move, `k8s.io/apiextensions-apiserver` stayed at v0.37.2 for one step, and the module failed with the same `v6`/`v7` error. **It failed only under `-tags=envtest`**, because that is the only build that compiles the apply configurations - `go build ./...` and `make test` were both green.

## If you need to add a tool

Add it, then run `go build ./...` **and** `go vet -tags=envtest ./...`, and check `grep -E 'k8s.io/|structured-merge-diff' go.mod`. Every `k8s.io/*` module with a `v0.x` version should be on the same minor, and `structured-merge-diff` should appear at one major version only. If the tool moved one of them and not the rest, it is not safe to add as it stands. The `k8s.io/*` line is set by what cargoship requires - cluster-api v1.14.4 and controller-runtime v0.25.3 both ask for an older one - so a `go get -u` across those modules is not a routine upgrade.
