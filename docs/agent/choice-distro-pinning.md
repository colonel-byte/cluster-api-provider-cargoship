# A tagged distro reference is resolved once, and a republished tag is not followed

`spec.distro.ociRef` may name a tag. Before the first converge for it, the controller resolves the tag to a digest, records the digest in `status.distro.digest`, and hands the converge Job the reference pinned to it. Every later converge for the same reference pulls that digest. A package rebuilt and republished behind the same tag changes nothing: no converge starts, and a converge that starts for another reason - a machine added - installs what the fleet already runs.

**Change the reference to adopt a new package.** A new tag or a digest both work, and either drops the recorded digest. So does changing `spec.distro.arch`, because the digest is one architecture's manifest; `status.distro.arch` records which.

## Why it is resolved once rather than every time

This provider has no rollout: a converge upgrades every host in place ([`choice-no-rollout.md`](choice-no-rollout.md)). Re-resolving a tag at every converge would let a registry push turn "add a worker" into an unsupervised upgrade of the whole fleet. Before the converge moved into a Job that is what happened, because cargoship resolved the tag itself on every apply, and it was recorded here as a limitation.

Resolving once is also what `status.distro.digest` needs to be worth reading. It is the package the fleet was converged to, and it is a reference: `<repository>@<digest>` can be pasted into `ociRef`.

## Why the fingerprint still hashes the tag

The desired-state fingerprint hashes the reference as written, not the digest. Folding the digest in would mean asking the registry on every reconcile, so a registry that is down would flap the `Converged` condition on a fleet that is already converged. And it would make a republished tag start a converge nobody asked for, which is the thing [`choice-record-discovery.md`](choice-record-discovery.md) gates behind an annotation for packages named by `registry` and `name`.

So the registry is asked for a digest only when none is recorded for the reference: while a new cluster's machines boot, and otherwise when a converge is about to be stamped - see `resolveDigest`. A converged fleet resyncing asks it nothing.

## Why a new cluster resolves it while its machines boot

A wrong tag, a refused credential or a missing CA can be reported before there is a machine to converge, so `resolveEarly` runs on each pass that is waiting for an address or for SSH, until it has a digest. It only reports: the failure goes on the `Converged` condition and the machines go on booting, because they do not need the registry yet and an outage that is over by the time they are up should cost nothing. The converge still cannot start without a digest.

The tag is therefore pinned when the cluster starts booting and not when its first converge starts. A package republished in between is not picked up, which is the same rule as everywhere else on this page, applied earlier.

## How it is resolved

`converge.ResolveDigest` does the first step of cargoship's own pull without the pull: `coci.NewRemote` and `ResolveRoot`, one manifest resolution. An earlier version of this record said the primitive was missing, and that was true only of `coci.Resolve`, which insists on a layer selector and returns `ErrLayerRequired` for a distro package's many layers.

Three details that are easy to get wrong:

- **The digest is the manifest's, not the index's.** A published package's root is a multi-architecture index. Resolving for an architecture gives the one manifest, and pinning to that means the pod pulls the same package whatever architecture it happens to run on.
- **The architecture fallback is the pull's.** With `spec.distro.arch` empty the pull matches its own process's architecture and, where nothing matches, takes the package's only manifest. The resolve does both, or the two would disagree about what a reference names.
- **Credentials are passed per call.** The resolve is handed the pull secret through `oci.WithCredentialFunc`, and answers with no credentials for a registry the secret does not name. It never falls back to the controller's shared Docker configuration, which holds other control planes' credentials. See [`choice-registry-credentials.md`](choice-registry-credentials.md).

## What it leaves

- **A republished tag is not noticed at all for an `ociRef`.** Nothing reports that the tag has moved. A package named by `registry` and `name` does report it, in `status.distro.recordDigest`, and follows it when annotated - in which case every converge resolves the reference again rather than reusing the recorded digest.
- **The controller has to reach the registry**, with the pull secret and CA the pod would use, to resolve a tag it has not resolved yet. A reference that already names a digest is never looked up.
- **The digest says which bytes, not whose.** That is the signature's job, and `converge.VerifyPackage` checks it from the controller without pulling the package: the signature covers `distro.yaml`, which holds the hash of `checksums.txt`, which holds the hash of every other file, and a layer's digest in the manifest is its file's hash. The pod still verifies as it pulls, because only it reads the files. Do not drop that check because this one exists. Cargoship v0.40.0 and later also sign the numbered directories a build extracts archives in, such as `1/bin/rke2`, and never publish them, so `checkLayers` does not treat those as missing.

Do not work around the first by folding a timestamp or the reconcile count into the fingerprint. That would make the fingerprint change on every pass, which turns the drift interval into "re-converge the entire fleet over SSH every ten minutes" - the cost control the fingerprint exists to provide, removed.
