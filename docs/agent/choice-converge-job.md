# The converge runs in a Job, not in the controller

A `CargoshipControlPlane` reconcile never runs cargoship's apply. It stamps a `batch/v1` Job whose pod runs this binary's own `converge` subcommand, returns, and the reconciles that follow observe the Job. The pattern - and a good part of the code in [`convergejob.go`](../../controlplane/internal/controller/convergejob.go) - is ported from [`cluster-api-addon-provider-zarf`](https://github.com/colonel-byte/cluster-api-addon-provider-zarf), whose `docs/agent/choice-deploy-job.md` makes the same decision for zarf deploys.

Before this the apply ran in a goroutine inside the manager, held by a `converge.Runner`. That is gone, and these are the reasons not to bring it back.

## What the Job buys

- **A converge outlives the manager.** A restart or a leader change used to kill an apply mid-phase, and the new leader started over. The Job is the in-flight converge now, and a manager that comes back finds it.
- **Cargoship's process-wide state is per converge.** `$DOCKER_CONFIG`, the cache and temp paths and zarf's logger are globals. Two clusters converging in one process shared all of them, which is where the "last converge to start wins" rule in [`choice-registry-credentials.md`](choice-registry-credentials.md) came from. A pod per converge has its own.
- **The manager holds less.** It no longer needs 20 GiB of scratch space, it opens no SSH session, and no fleet's key is parsed in its address space.
- **Anything that runs on the deploying machine runs in a pod that can do one thing.** Cargoship has no apply-time hooks today and says so - `pkg/phase/05_manager.go`: "running scripts around a cargoship run is the Ansible collection's job". If that changes, a command run locally would have run inside a manager holding cluster-wide secret access. In the pod it runs beside one cluster's key and a service account that may patch one secret.

## The contract: files in, one secret out

The controller does everything up to the fingerprint itself - inventory, `valuesFrom`, registry credentials, package resolution - and writes the result as `<name>-<hash>-converge-spec`, a secret the pod mounts:

| File             | What it is                                                                                          |
| ---------------- | --------------------------------------------------------------------------------------------------- |
| `cluster.yaml`   | The cargoship cluster document, with merged values and registry credentials in the clear            |
| `options.json`   | The fingerprint and the apply options, including the package reference pinned to a digest           |
| `ssh-privatekey` | The key the fleet is reached with. See [`choice-in-memory-ssh-key.md`](choice-in-memory-ssh-key.md) |
| `config.json`    | The Docker configuration the package pull authenticates with, when there is one                     |

The package reference in `options.json` always names a digest. The controller resolves a tag before it stamps the Job, so the pod pulls what the controller recorded in `status.distro.digest` and not whatever the tag has moved to by the time the pod is scheduled; see [`choice-distro-pinning.md`](choice-distro-pinning.md). The controller also refuses to stamp the Job for a package whose signature does not verify, so no pod holding a fleet's key starts for one; the pod verifies again after it pulls, because the controller has only read the metadata.

The pod reports to `<name>-<hash>-converge-result`: `report.json` while it runs and when it ends, and `kubeconfig` when it succeeded. Its service account's role grants `patch` on that one secret by name and nothing else, and the controller copies the kubeconfig to `<cluster>-kubeconfig` itself. A pod that could write the kubeconfig secret directly would need a wider grant for no gain; one that could patch its own `CargoshipControlPlane` status would be handing a write credential to whatever the apply runs.

The zarf provider returns its result in the pod's termination message. That does not fit here: the message is capped at 4096 bytes, a kubeconfig is a credential, and the per-host summary grows with the fleet.

## Everything is in the controller's namespace

Two namespaces, both in the management cluster, and neither is anything on the workload cluster. The **control plane's namespace** is the one the `CargoshipControlPlane` object is in - the per-cluster namespace that also holds its `Cluster`, its `Machine`s and the `<cluster>-kubeconfig` secret. The **controller's namespace** is the one the control-plane manager's pod runs in, `cacpc-system` in the default install.

The Job, its service account, role and binding, and both secrets live in the controller's namespace, not the control plane's. A pod mounts secrets from its own namespace only, so a Job beside the control plane would mean a copy of the SSH key there - and, for a key borrowed through `--secret-namespaces`, a copy readable by a tenant who had only been allowed to use it. The zarf provider does not have this problem, because the kubeconfig its Job mounts is already a secret in that namespace.

What that costs is ownership. Nothing carries an owner reference; each object carries `controlplane.cluster.x-k8s.io/converge-owner: <namespace>/<name>`, which is what maps a Job's change to a reconcile, and `removeConverge` deletes all of it before the finalizer is released. Do not move the Job back beside the control plane to get garbage collection for free.

## The rules that did not change

- **No timers.** The Job has no `activeDeadlineSeconds`, no `ttlSecondsAfterFinished`, and `backoffLimit: 0`. The reconcile owns retries, because it rebuilds the inventory before each one. A pod that is pending - unschedulable, pulling its image - is one more thing to wait for, not an error.
- **One converge per fleet.** The Job has a fixed name, `<name>-<hash>-converge`, where the hash is of the control plane's namespace and name. A Job running for a fingerprint that is no longer the desired one is deleted in the foreground, and the next is not stamped until it has gone: cargoship takes a cluster lock on every host, so a second apply beside one still unwinding fails on the lock. See [`choice-one-converge.md`](choice-one-converge.md).
- **`status.lastAppliedHash` is the record**, not the Job. A finished Job is annotated as absorbed and kept, so its logs can be read, until the next converge replaces it. Clearing the hash still forces a converge.

## Placement and resources

Moving the apply out of the manager does not by itself keep two fleets' uploads apart: two Jobs can land on one node and share its network interface. So the pod carries a **preferred** anti-affinity against any other converge, matched on the presence of the `cluster-namespace` label because matching the cluster's name would only ever match itself. It is not required, because with fewer nodes than converges a required rule holds a fleet back until another one finishes, and a single-node management cluster is an ordinary one.

`spec.convergeJob.resources` is beside `spec.apply` and not in it. Everything in `spec.apply` is hashed into the desired-state fingerprint, so a memory limit there would walk the whole fleet over SSH each time it was tuned. The default requests are an estimate and not a measurement, and there is no default limit: a limit too low for a package kills every converge of it.

## What it costs

- **The SSH key is in a second secret, and on a tmpfs.** This is the part of [`choice-in-memory-ssh-key.md`](choice-in-memory-ssh-key.md) that no longer holds, and that record says what replaced it.
- **Nothing the Job needs is owned by the control plane.** See the next section: an owner reference cannot cross namespaces, so the controller watches the Job by an annotation and deletes everything itself, under the control plane's finalizer.
- **A tenant cannot read a converge's logs.** They are in the controller's namespace, with the key.
- **Merged values and registry credentials are at rest in the spec secret**, where before they existed only in the manager's memory. They are in a secret, owned by the control plane and deleted with it, and nowhere else.
- **Every converge pulls the package again.** The pod's cache is an `emptyDir`. The fingerprint gate bounds how often that happens; nothing persists the blobs between runs.
- **Host keys are trusted on first use by every pod**, where the manager did so once per restart.
- **The manager can create service accounts, roles and role bindings.** It can only grant what it holds, which is why the grant it makes is `patch` on a secret.

## Do not

- Give the pod a credential to read secrets through the API in place of the mount. It trades a file on a tmpfs for a management-cluster token in the one process an apply-time command would run in.
- Add `activeDeadlineSeconds` to bound a slow converge. A fleet that takes forty minutes is not an error; see the top of `AGENTS.md`.
- Suffix the Job's name with the fingerprint so that two can exist. One name is what makes "at most one converge per fleet" a property of the API server rather than of the controller's bookkeeping.
