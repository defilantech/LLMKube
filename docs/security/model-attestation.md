# Requiring model attestations

LLMKube can refuse to serve a model that has no
[Socair](https://github.com/defilantech/socair-verify) attestation from a key
you trust. An attestation is a signed statement about one exact model file: an
in-toto Statement whose subject is the file's SHA-256, carrying the Socair
assurance report, in a DSSE envelope signed with Ed25519. It verifies offline,
so it works in air-gapped clusters.

The gate binds three things together:

1. `spec.sha256` (single-file Model) or every entry of `spec.files` (and
   `spec.mmproj`) pinned in `spec.fileSha256` (multi-file Model) names the
   exact digest(s) the attestation must cover.
2. The attestation's signature must come from a key in the cluster's trust
   policy, and its report must authorize promotion.
3. The model download already verifies the fetched file(s) against
   `spec.sha256` or `spec.fileSha256`, so the bytes served are the bytes that
   were attested.

## Modes

The controller flag `--model-attestation` (chart value `modelAttestation.mode`):

| Mode | Behavior |
|---|---|
| `off` (default) | Attestations are ignored, except by a Model with [`filesFrom: Attestation`](#staging-the-attested-files-filesfrom-attestation). |
| `warn` | Each Model is verified and the result is reported on its `AttestationVerified` condition. Nothing is blocked, except a Model with `filesFrom: Attestation`. |
| `enforce` | A Model without an admitted attestation is `Failed` with reason `ModelAttestationRejected`, never becomes `Ready`, and so no InferenceService deploys it. |

Start with `warn` to see which Models would be refused, then switch to
`enforce`.

The check runs in the controller on every reconcile, before any download and
before the Ready short-circuit. Removing a key from the trust policy, or
replacing an attestation, takes effect on the next reconcile; a refused Model
is rechecked every minute, so creating a missing ConfigMap fixes it without
touching the Model. A Model that was already serving keeps its existing
Deployment until it is changed; the refusal stops new deployments, not running
ones.

## Trusted keys

Put the public keys you trust in a ConfigMap, one per key ending in `.pub`:

    kubectl -n llmkube-system create configmap socair-trusted-keys \
      --from-file=operator.pub

and point the controller at it:

```yaml
modelAttestation:
  mode: enforce
  trustedKeysConfigMap: llmkube-system/socair-trusted-keys
  # Admit attestations where some checks were NOT_TESTED and a named person
  # accepted them. Off by default.
  allowConditions: false
  # Refuse attestations older than this; empty disables the age check.
  maxAge: 2160h
```

## Attesting a Model

Scan and sign the model file with Socair, then store the envelope in a
ConfigMap in the Model's namespace:

    socair scan model.gguf > report.json
    socair sign --key operator.key --report report.json   # writes report.dsse.json
    kubectl create configmap qwen3-attestation \
      --from-file=attestation.dsse.json=report.dsse.json

```yaml
apiVersion: inference.llmkube.dev/v1alpha1
kind: Model
metadata:
  name: qwen3
spec:
  source: https://models.internal/qwen3-8b-q4_k_m.gguf
  sha256: 7c5d3f4b8b76583b...   # the file the attestation is for
  attestation:
    configMapKeyRef:
      name: qwen3-attestation
      key: attestation.dsse.json
```

### Multi-file models (`spec.files`)

For a sharded or multi-file model directory (such as a Hugging Face
`safetensors` checkpoint), scan the whole model directory with Socair. Socair
hashes every file in the directory into a canonical `socair.modeldir/v1`
manifest digest and embeds the per-file hashes in the signed report:

    socair scan ./embeddinggemma-2 > report.json
    socair sign --key operator.key --report report.json
    kubectl create configmap embeddinggemma-2-attestation \
      --from-file=attestation.dsse.json=report.dsse.json

On the `Model`, list repo-relative paths in `spec.files` (no explicit URLs or
`spec.fileDestinations` renames) and pin them in `spec.fileSha256`, or leave the
digests out and let the attestation supply them (see
[Globs and files without a digest](#globs-and-files-without-a-digest)). Files
from the scanned repository that the `Model` does not stage (such as `README.md`
or `LICENSE`) may be omitted from `spec.files`:

```yaml
apiVersion: inference.llmkube.dev/v1alpha1
kind: Model
metadata:
  name: embeddinggemma-2
spec:
  source: hf://google/embeddinggemma-2@f9972ac22e696a105c482202646979e33e4b5a1e
  format: safetensors
  files:
    - config.json
    - 1_Pooling/config.json
    - model.safetensors
    - tokenizer.json
    - tokenizer_config.json
  fileSha256:
    config.json: 3a96af8b05e81ec556167cafc7a58db88ab06209f67df42138937b8cba224cd2
    1_Pooling/config.json: 49adeada8f676435253f748a5a1ee21c3caffa71b2e92490a1e1357d1d37a728
    model.safetensors: 8e4429d21a15eeb81dbec362b36a3d16d67c4f3c5eff0f078efaa0f9578702ac
    tokenizer.json: eb2e57ceac240f8b46da07438af16f2912dbc2abf4a1a8404f35842c83407978
    tokenizer_config.json: 8882b3c7b32088340d2a62257a4ac795e67e3a61f5d74a445ae6942b4ffa61df
  attestation:
    configMapKeyRef:
      name: embeddinggemma-2-attestation
      key: attestation.dsse.json
```

The controller verifies the signature, recomputes the `socair.modeldir/v1`
manifest digest over `artifact.files` and checks it against the signed subject
digest, and checks that every staged file in `spec.files` (and `spec.mmproj`)
is present in the attested directory with the exact SHA-256 pinned in
`spec.fileSha256`.

#### Globs and files without a digest

Under `enforce`, `spec.files` may hold globs and files that `spec.fileSha256`
does not pin:

```yaml
spec:
  source: nvidia/GLM-5.3-Flash-NVFP4
  format: safetensors
  files: [config.json, "*.json", "*.jinja", "*.safetensors"]
  attestation:
    configMapKeyRef:
      name: glm-5-3-flash-attestation
      key: attestation.dsse.json
```

Once the attestation is admitted, the controller selects the files from the
attested list, not from the repository's, and pins each to its attested digest
before any download. The result is in `status.attestedFiles`. A repository file
that was not scanned is never staged, a file that changed since the scan fails
its download, and a pattern that matches no attested file refuses the Model.
As with `filesFrom`, the operator must stage the files.

`warn` never blocks, so it does not pin these files. `AttestationVerified` is
then `Unknown` with the reason `FilesNotPinned`: the signature is good, but
nothing checks the downloaded bytes.

### Staging the attested files (`filesFrom: Attestation`)

A directory report already lists every file with its digest, so a `Model` can
take its file list from the attestation instead of repeating it:

```yaml
apiVersion: inference.llmkube.dev/v1alpha1
kind: Model
metadata:
  name: embeddinggemma-2
spec:
  source: google/embeddinggemma-2     # must be the attested repository
  format: safetensors
  filesFrom: Attestation              # stage exactly the attested files
  attestation:
    configMapKeyRef:
      name: embeddinggemma-2-attestation
      key: attestation.dsse.json
```

The controller verifies the envelope and applies the policy before it reads the
list. It then stages every file of the scanned directory (a `README.md`
included) from the attested commit, each verified against its attested SHA-256,
and records the set in `status.attestedFiles`. Prefetch works as it does for
`spec.files`, and no download starts for a Model whose attestation is refused.

- **It needs trusted keys in every mode.** The attestation is the only file
  list, so a rejected one fails the Model under `warn` and `off` as well as
  `enforce`. With `mode: "off"`, set `modelAttestation.trustedKeysConfigMap`
  alone; without it the Model is refused.
- **The report must name its origin.** `spec.source` has to be the Hugging Face
  repository in the report's `repo_url` (`org/name`, `hf://org/name` and
  `https://huggingface.co/org/name` are the same repository), and the report
  must carry a full `commit_sha`. A revision in `spec.source` must be that
  commit, or the branch or tag that was scanned. For a mirror, keep the
  repository name in `spec.source` and set `HF_ENDPOINT` in the
  `sourceSecretRef` Secret.
- **Code files are refused by default.** A file with the role `code` (Python
  that `trust_remote_code` would import), or with no role, refuses the Model and
  is named in the condition. Set `spec.attestation.allowCodeFiles: true` to
  stage them. This applies to `filesFrom` only.
- **One GGUF model per directory.** A repository with several quantizations is
  refused, since nothing says which to serve; list the file in `spec.files`.
- **The operator must stage the files.** An InferenceService that sets
  `skipModelInit`, or whose runtime downloads the repository itself unless
  `stageModel` is set, is refused: nothing would check what it fetched. Metal
  Models are refused for the same reason.

It cannot be combined with `files`, `fileSha256`, `fileDestinations` or
`sha256`. `spec.mmproj` may name one of the attested files. At most 256 files
can be staged.

## What is refused

Each refusal names its reason on the Model's `Degraded` and
`AttestationVerified` conditions:

- no `spec.attestation`, or no `spec.sha256` (single-file);
- an explicit URL or `spec.fileDestinations` rename on a multi-file Model;
- an `oci://`, `pvc://` or local source on a multi-file Model: its files are
  mounted as they are, and nothing compares them with the attested digests;
- a glob in `spec.files` that matches no attested file;
- the attestation ConfigMap or key is missing;
- no valid signature by a trusted key (including one altered bit);
- an attestation for a different digest than `spec.sha256`, a single-file
  attestation supplied for a multi-file Model, a staged file absent from the
  attested directory, or a `spec.fileSha256` digest that disagrees with the
  attested file;
- a report whose promotion state is withheld or escalated, or
  `authorized_with_conditions` when `allowConditions` is off;
- an attestation older than `maxAge`;
- with `filesFrom: Attestation`, in any mode: no trusted keys, a `spec.source`
  that is not the attested repository or revision, a report without a repository
  or commit, or a `code` file without `allowCodeFiles`.

An admitted attestation means a key you trust vouched for Socair's report on
that exact file. It does not certify more than the report's own bounded
statement, which names what was and was not tested.
