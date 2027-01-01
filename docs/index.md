# cluster-api-provider-cargoship
[![Latest Release](https://img.shields.io/github/v/release/colonel-byte/cluster-api-provider-cargoship)](https://github.com/colonel-byte/cluster-api-provider-cargoship/releases)
[![Go version](https://img.shields.io/github/go-mod/go-version/colonel-byte/cluster-api-provider-cargoship?filename=go.mod)](https://pkg.go.dev/github.com/colonel-byte/cluster-api-provider-cargoship)
[![Build Status](https://img.shields.io/github/actions/workflow/status/colonel-byte/cluster-api-provider-cargoship/release.yaml)](https://github.com/colonel-byte/cluster-api-provider-cargoship/actions/workflows/release.yaml)
[![Unit tests](https://img.shields.io/github/actions/workflow/status/colonel-byte/cluster-api-provider-cargoship/unit-tests.yaml?label=unit%20tests)](https://github.com/colonel-byte/cluster-api-provider-cargoship/actions/workflows/unit-tests.yaml)
[![OpenSSF Scorecard](https://api.scorecard.dev/projects/github.com/colonel-byte/cluster-api-provider-cargoship/badge)](https://securityscorecards.dev/viewer/?uri=github.com/colonel-byte/cluster-api-provider-cargoship)

A Cluster API bootstrap and control-plane provider that stands up Kubernetes with [cargoship](https://github.com/colonel-byte/cargoship) instead of kubeadm.

Cargoship builds offline K3s, RKE2 and upstream Kubernetes packages and installs them over SSH from a management node. This provider does the same thing from a management *cluster*: it creates the `Machine` objects, waits for an infrastructure provider to give them addresses, and then converges the whole fleet - control plane and workers together - with one `cargoship apply`. Rancher Turtles imports the result like any other Cluster API cluster, with no cargoship-specific configuration on the Turtles side.

## Why not a timer

Every infrastructure provider takes its own unpredictable time to produce a machine with an address, and the Kubernetes API then takes its own unpredictable time after that. A design with a timeout in it is wrong for at least one provider.

There are no timers here. Cargoship's `apply` is a converge rather than an install - each phase decides per host whether it has anything to do - so every reconcile rebuilds the host list from **whatever machines currently have an address**, converges those, and lets the next reconcile pick up the ones that arrived late. A machine that boots in 40 seconds and one that boots in 11 minutes take the same code path, and nothing anywhere gives up because something took too long.

The one long operation is the cargoship apply itself, which walks every host over SSH and takes minutes. It cannot be suspended and resumed, so the reconcile does not call it directly: it starts at most one converge per cluster and the reconciles that follow observe the one that is running. Everything else - an address appearing, SSH beginning to answer, the API server beginning to answer - is an ordinary requeue.

## Installation

```sh
clusterctl init \
  --infrastructure vsphere \
  --bootstrap cargoship \
  --control-plane cargoship
```

`clusterctl` needs to know where the provider lives until it is in the built-in list. Add this to `~/.config/cluster-api/clusterctl.yaml`:

```yaml
providers:
  - name: cargoship
    url: https://github.com/colonel-byte/cluster-api-provider-cargoship/releases/latest/bootstrap-components.yaml
    type: BootstrapProvider
  - name: cargoship
    url: https://github.com/colonel-byte/cluster-api-provider-cargoship/releases/latest/control-plane-components.yaml
    type: ControlPlaneProvider
```

## Usage

The SSH key the controller connects with, and the only secret this provider needs:

```sh
ssh-keygen -t ed25519 -N '' -f cluster-key
kubectl create secret generic fleet-ssh \
  --type=kubernetes.io/ssh-auth \
  --from-file=ssh-privatekey=cluster-key
```

The key is read into memory and handed to the SSH client as an auth method. It is never written to the controller's filesystem - the bootstrap provider derives the public half from the same secret and authorizes it on every machine, so there is no second key to keep in step.

A control plane:

```yaml
apiVersion: controlplane.cluster.x-k8s.io/v1alpha1
kind: CargoshipControlPlane
metadata:
  name: fleet
spec:
  replicas: 3
  version: v1.34.1
  distro:
    # Pin to a digest. A tag that is republished underneath a running cluster is not picked up;
    # see docs/agent/choice-distro-pinning.md.
    ociRef: oci://ghcr.io/example/k3s@sha256:1f5c...
    # Or name the package and let the registry's own records say where it is, which is what an
    # air gap wants - with fromZarfState, a Zarf registry needs no pull secret and no CA secret
    # either. See docs/guides/registry.md:
    #   fromZarfState: true
    #   registry: zarf-docker-registry.zarf.svc.cluster.local:5000
    #   name: k3s
    #   packageVersion: 1.34.1
    # Name a Cosign public key and the package's signature has to verify against it before
    # anything reaches a host. See docs/guides/registry.md:
    #   signatureKeySecretRef:
    #     name: cosign-pubkey
    arch: amd64
  ssh:
    user: rocky
    privateKeySecretRef:
      # Optionally `namespace:` too, for a secret elsewhere; the controller refuses one unless it
      # was started with --secret-namespaces. See docs/guides/registry.md.
      name: fleet-ssh
  machineTemplate:
    spec:
      infrastructureRef:
        apiGroup: infrastructure.cluster.x-k8s.io
        kind: VSphereMachineTemplate
        name: fleet-cp
  clusterConfig:
    # cargoship's own spec.config, verbatim: tlsSan, trust, images, registries, profiles, values.
    values:
      cni: cilium
    profiles:
      gpu:
        engine:
          labels:
            nvidia.com/gpu: "true"
  apply:
    modifyHosts: true
    modifyFirewall: true
    labelNodes: true
    # Optional. Cap what the converge uploads per second, across the whole fleet:
    #   uploadLimit: 4MiB
    # And how a restarted node is checked before the next one goes down - these are the defaults:
    #   nodeReady:
    #     intervalSeconds: 10
    #     passes: 3
```

Workers come from an ordinary `MachineDeployment` pointing at a `CargoshipConfigTemplate`. **The deployment's name is the cargoship profile**, so the `gpu` deployment below picks up the `gpu` profile above - its node labels, taints, firewall rules and concurrency - with nothing else to wire together. From a [`ClusterClass`](guides/clusterclass.md) it is the machine-deployment class name instead, because Cluster API generates the object's name and carries the class in a label.

A K3s package needs a shared datastore for more than one controller: `cluster-init: true` or `datastore-endpoint` under its `spec.config.engine.config`, either written there or set through `clusterConfig.values` where the package maps or templates it. K3s otherwise defaults to SQLite, which a second controller cannot join, so a new cluster with `replicas` above one and neither key is refused on the `Converged` condition before any host is touched. RKE2 always runs etcd and needs neither.

A package that lists kernel modules under its `spec.config.os.kernel` has them enabled by the converge, and **a host missing one is rebooted**. Hosts go one at a time, a host already in the cluster is drained first and has to be `Ready` again before the next goes down, and no controller is rebooted while another is down. That includes a fleet that is already running: converges before cargoship v0.50.0 never enabled the modules, so the first converge after upgrading this provider drains and reboots every host whose image does not already carry `/etc/modules-load.d/<module>.conf` for each one. Each host's drain, reboot and return to `Ready` has to fit inside `spec.apply.timeoutSeconds` where that is set.

`spec.controlPlaneEndpoint.host` reaches the package as well as the inventory. The converge writes it to cargoship's `spec.config.loadbalancer` - a `loadbalancer` in `clusterConfig` is ignored, because the endpoint is the Cluster API contract field for it - and an install-time template inside the package reads the same address as `{{ .Cluster.LoadBalancer }}`. So a package carrying its own kube-vip static pod advertises exactly the endpoint this control plane publishes, with the address written once and nothing to reconcile. Set it even for a single controller: with `controlPlaneEndpoint` empty the controller falls back to the first control-plane machine's address, which is right for one node and hands such a package a node IP to advertise as a VIP.

## How it differs from KubeadmControlPlane

|                   | KubeadmControlPlane                       | CargoshipControlPlane                         |
| ----------------- | ----------------------------------------- | --------------------------------------------- |
| Install mechanism | cloud-init on each machine                | SSH from the management cluster               |
| Bootstrap data    | the whole install                         | an authorized key, so cargoship can connect   |
| Scope             | control-plane machines                    | the whole fleet, in one converge              |
| Worker joins      | a separate bootstrap provider per machine | the same converge                             |
| Node removal      | drain and delete                          | drain, delete, then re-converge the survivors |

The scope row is the real difference and the reason for the design: a cargoship fleet shares an `/etc/hosts` file and a firewall across every host, so two uncoordinated SSH walks over it would fight. See [`docs/agent/choice-one-converge.md`](agent/choice-one-converge.md).

The node-removal row is the second. A machine Cluster API is destroying needs no `cargoship reset` - but the machines that remain need their `/etc/hosts` and firewall rules rewritten without it, and a departing control-plane member needs to leave etcd first. Both are handled with a Cluster API pre-terminate hook: Cluster API cordons and drains the node, then blocks the infrastructure provider from destroying the instance until the controller releases the hook. The controller converges the survivors in that window, waits for the replacement to have joined and - where `spec.apply.labelNodes` is on - to carry its role label, and then lets the instance go. See [`docs/guides/node-removal.md`](guides/node-removal.md).

## Not yet supported

Stated plainly, because each of these is a thing an operator will reach for:

- **No rollout.** Nothing is surged and no machine is replaced. A change to `spec.version` is refused on the `Converged` condition unless the `controlplane.cluster.x-k8s.io/approve-version-change` annotation names the new version; approving it lets cargoship's own upgrade phases walk every host in place, unsequenced and unsupervised by this controller. Wiring that to a real Cluster API rollout is its own piece of work - see [`docs/agent/choice-no-rollout.md`](agent/choice-no-rollout.md).
- **No tag-to-digest resolution.** A republished tag behind an `ociRef` is not noticed. Pin the reference. A package named by `registry` and `name` instead is noticed, because the registry's record of it carries a content digest - but following it still takes the `controlplane.cluster.x-k8s.io/adopt-republished-package` annotation, since this provider has no rollout.
- **No discovering a version.** `packageVersion` is required alongside `name`: nothing takes the newest package a registry holds, because that would converge a fleet whenever somebody published one.
- **No encrypted registry credentials.** Cargoship's keyring type is not reachable from outside its module.
- **No client certificate to the package registry.** A pull secret and the registry's CA are both handled - see [`docs/guides/registry.md`](guides/registry.md) - but nothing presents a client certificate, so a registry that *requires* one cannot be pulled from. A Zarf-managed registry is not one of those: it verifies a client certificate where one is offered and never demands it.
- **No MachineHealthCheck remediation**, etcd backup or restore.
- **A `ClusterClass` composes, but a topology upgrade is still in place.** `CargoshipControlPlaneTemplate` and `CargoshipConfigTemplate` are the two halves a class needs - see [`docs/guides/clusterclass.md`](guides/clusterclass.md) - and editing `version:` in a topology means an unsequenced in-place upgrade rather than a rollout, approved through the topology's own annotations. There is no `clusterctl generate cluster` flavor yet.

## Development

```sh
make generate         # CRDs, RBAC and deepcopy functions
make test             # unit tests, with the race detector
make verify           # fail if a generator would change a checked-in file
make release-manifests  # the three files clusterctl downloads
make zarf-package     # the air-gapped Zarf package, built from those manifests
make zarf-package-dev # the same package, carrying images built from this tree
```

The repository vendors its dependencies, so everything above works with no network access - apart from `make zarf-package`, which pulls the published controller images, and `make zarf-package-dev`, which builds its own with `docker` and still pulls the published Turtles artifact. See [`docs/dev/e2e-tests.md`](dev/e2e-tests.md) for the end-to-end suite, which drives a real fleet of virtual machines - the Docker infrastructure provider's containers run no sshd, so they cannot be used to test a converge.

## License

Apache 2.0. See [`LICENSE`](https://github.com/colonel-byte/cluster-api-provider-cargoship/blob/main/LICENSE).
