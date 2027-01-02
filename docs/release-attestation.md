# Release attestation

A *release* is an image that Bahia can show was built from a named commit by
a named workflow, with its tests passed, and with a bill of materials and a
provenance statement stored beside it. Bahia records a release only from a
signed release attestation (kind 4903), and it checks every link itself.

## The chain

| Link | Event | Signed by | Says |
|---|---|---|---|
| Run | 5401 | a dispatcher in `hiveci.trusted_ci_pubkeys` | repository, branch, commit, tree, workflow file and its digest, the key that will sign the result |
| Result | 5402 | the key the run names, or a worker in `hiveci.trusted_loom_worker_pubkeys` | success, image digest, SBOM digest, provenance digest, build image, test counts, log |
| Documents | registry | — | the image manifest, the SBOM and the provenance statement, fetched by digest from the image's repository |
| Attestation | 4903 | an attestor in `hiveci.trusted_release_attestors` | the same facts, as one release document |

The release workflows produce the result and the documents through
`scripts/hive-release.sh`.

## The attestor

With `hiveci.release_attestor.enabled`, Bahia attests releases itself. When a
trusted build result arrives that names an SBOM and a provenance statement,
the attestor reads the signed run and result, fetches the three documents,
and signs the attestation. It signs nothing the checks below would refuse,
and it says why in the log (`release not attested`) when it refuses. A build
result without release evidence is an ordinary build and is left alone.

The attestor signs through Signet as an identity of its own. It is never the
service key. Attesting the same result twice gives the same event.

```yaml
hiveci:
  trusted_release_attestors:
    - <attestor public key, hex>
  release_attestor:
    enabled: true
    signet_bunker_uri_ref: <secret id>          # the attestor identity's bunker URI
    signet_client_secret_key_ref: <secret id>   # the client key for that bunker
```

The two credentials are secrets in Bahia's secret store, named here by their
secret id. The daemon reads them from the store each time it connects to
Signet, so their text is in no configuration file or environment, a daemon
whose store is not yet reachable still starts (it attests nothing until the
connection exists, and the `signet-release-attestor` health check says so),
and a credential that is re-pointed is used from the next connection on.
`signet_bunker_uri` and `signet_client_secret_key` take the text directly
instead, for a development stack; give one form per credential, not both.

## What is checked

- The run is signed by a trusted dispatcher and names the tree and the
  workflow digest; the result is signed by the key the run names or by a
  trusted worker, reports success and a green test summary.
- The image digest is a single image manifest. The SBOM is CycloneDX or SPDX.
  The provenance statement names the same repository, ref, commit, tree,
  workflow, workflow digest, build image, test counts and SBOM digest.
- The pipeline policy for the repository and workflow allows it: its metadata
  names the image repository (`release_image_repository`) and the attestors
  (`release_attestors`), may pin the workflow digest (`workflow_digest`), and
  says whether tests (`tests_required`, default yes) and a review
  (`review_required`, default no) are required.
