# Installing the provider with the Cluster API Operator

The [Cluster API Operator](https://cluster-api-operator.sigs.k8s.io) is the sig-maintained operator that [Rancher Turtles](rancher-turtles.md) wraps, and it installs providers the same way Turtles does - declare an object, the operator fetches and applies the components. This guide is for clusters running the operator on its own. Everything the [install guide](install.md) says still holds: the SSH key secret, the control-plane controller's storage, and the contract labels on the CRDs are the same install however the components arrive.

## Declare both halves

Where Turtles has one `CAPIProvider` kind with a `spec.type`, the operator has a kind per type, in its own API group. The namespaces are not created for you, and the operator installs each provider into the namespace of the object that asked for it - using the two this repository's manifests already name keeps the log commands in the install guide working:

```sh
kubectl create namespace cabpc-system
kubectl create namespace cacpc-system
```

```yaml
apiVersion: operator.cluster.x-k8s.io/v1alpha2
kind: BootstrapProvider
metadata:
  name: cargoship
  namespace: cabpc-system
spec:
  version: v0.1.0
  fetchConfig:
    url: https://github.com/colonel-byte/cluster-api-provider-cargoship/releases
---
apiVersion: operator.cluster.x-k8s.io/v1alpha2
kind: ControlPlaneProvider
metadata:
  name: cargoship
  namespace: cacpc-system
spec:
  version: v0.1.0
  fetchConfig:
    url: https://github.com/colonel-byte/cluster-api-provider-cargoship/releases
```

Three things differ from the Turtles objects, and they are the things to get right:

- **`metadata.name` is the provider name.** There is no `spec.name` to fall back to: the operator resolves the provider from the object's own name, so both objects are called `cargoship` and are distinguished by kind. The suffixed names the Turtles guide uses would here declare providers called `cargoship-bootstrap` and `cargoship-control-plane`, which nothing publishes.
- **There is no `spec.type`.** The kind carries it.
- **`fetchConfig` is not optional for this provider.** The operator's built-in provider list is clusterctl's, and cargoship is not in it; an object without a `fetchConfig` asks the operator to look the provider up there and fails. Turtles' `ClusterctlConfig` central registry has no operator equivalent - each object carries its own `fetchConfig`.

As with Turtles, `spec.version` must be semver with a leading `v`, it names the release tag the operator reads (including the `metadata.yaml` carrying the contract version), and `variables`/`configSecret` stay unset because these components hold no clusterctl variables.

## Air-gapped

All three air-gapped routes in the [Turtles guide](rancher-turtles.md) work identically here, because they are the operator's own mechanisms - Turtles only passes them through. The ConfigMap commands, the label, the OCI artifact at `ghcr.io/colonel-byte/turtle/cargoship`, the image-override `configSecret`, and every caveat listed there apply unchanged; only the two objects they attach to are the ones above.

- **From ConfigMaps**: build the two labeled ConfigMaps exactly as [Air-gapped, with nothing to fetch](rancher-turtles.md#air-gapped-with-nothing-to-fetch) shows, and give both objects the selector instead of the URL:

  ```yaml
    fetchConfig:
      selector:
        matchLabels:
          provider-components: cargoship
  ```

- **From a registry**: mirror the release's OCI artifact as [Air-gapped, from a registry](rancher-turtles.md#air-gapped-from-a-registry) shows, and point `fetchConfig.oci` at the mirror.

### Or let the Zarf package carry it

The ConfigMaps and both objects above are pre-rendered into the [air-gapped Zarf package](install.md#installing-without-a-route-to-ghcrio) as its `sig-operator-artifacts` component - the operator-flavoured twin of `rancher-turtle-artifacts`, carrying the same ConfigMaps with `BootstrapProvider`/`ControlPlaneProvider` objects in place of the `CAPIProvider` wrappers:

```sh
zarf package deploy zarf-package-cluster-api-provider-cargoship-amd64-0.1.0.tar.zst \
  --components sig-operator-artifacts
```

The same three notes as the Turtles component: it is optional so it has to be named, the operator's CRDs have to be on the cluster first, and it is built at the version `zarf.yaml` pins. Deploy it **or** `rancher-turtle-artifacts`, never both - they install the same ConfigMaps, and the second Helm release Zarf generates would fight the first over ownership of them.

## Check it came up

```sh
kubectl get bootstrapproviders,controlplaneproviders --all-namespaces
```

Both rows reach `True` under `READY` with the release tag as `INSTALLEDVERSION`. A row that stays not-ready is the operator failing to fetch or apply the components, and its reason is in the operator controller's log rather than on the object.

## ClusterClass, and what this does not solve

The [ClusterClass notes](rancher-turtles.md#declaring-clusters-with-a-clusterclass) in the Turtles guide are about core Cluster API and this provider, not about Turtles, so they carry over whole: `CLUSTER_TOPOLOGY` goes in the **core** provider's `configSecret` (on the operator that is the `CoreProvider` object's `spec.configSecret`), and a topology version bump is an in-place upgrade this provider refuses until the approval annotation names the new version.

Likewise [what this does not solve](rancher-turtles.md#what-this-does-not-solve): the operator and `clusterctl` are two ways to install the same component manifests, and installing with one leaves the other unaware. A provider installed by the plain Zarf components or `clusterctl` shows nothing under `kubectl get bootstrapproviders` - deploy the next package to upgrade it, or delete it and declare the objects above to hand it over.
