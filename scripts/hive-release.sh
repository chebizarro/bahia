#!/usr/bin/env bash
# Releases one image from a Hive CI workflow.
#
# The tests run, the image is built and pushed, a software bill of materials
# and a provenance statement are stored beside it in the registry, and one
# BAHIA_ARTIFACT line reports all of it. The CI worker copies that line into
# the signed workflow result, which is what a release is checked against.
#
# Any step that fails ends the release: no BAHIA_ARTIFACT line is printed, so
# nothing is reported as built.
#
# The workflow sets:
#   IMAGE_REPO     registry repository the image is pushed to
#   REPO_ADDRESS   the repository's announcement coordinate (30617:<owner>:<id>)
#   WORKFLOW_PATH  path of the calling workflow file in the repository
# and may set DOCKERFILE, BUILD_CONTEXT, RELEASE_BRANCH, TEST_TARGET and
# IMAGE_TAG_PREFIX. Further arguments are passed to every `docker build`.
set -euo pipefail

: "${IMAGE_REPO:?IMAGE_REPO is required}"
: "${REPO_ADDRESS:?REPO_ADDRESS is required}"
: "${WORKFLOW_PATH:?WORKFLOW_PATH is required}"
dockerfile="${DOCKERFILE:-Dockerfile}"
build_context="${BUILD_CONTEXT:-.}"
branch="${RELEASE_BRANCH:-master}"
test_target="${TEST_TARGET:-test}"
# oras v1.3.0
oras_image="ghcr.io/oras-project/oras@sha256:6ce045ce069a89934d6666b8b49f9c4c0145201bd6de6dbe2aee267814c55468"
here="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"

fail() { echo "ERROR: $*" >&2; exit 1; }
sha256_of() { if command -v sha256sum >/dev/null; then sha256sum "$1" | cut -d' ' -f1; else shasum -a 256 "$1" | cut -d' ' -f1; fi; }
summary() { sed -n "s/^$1=\([0-9][0-9]*\)\$/\1/p" "$work/report/summary"; }

# Hive CI checks out a commit, not a branch: LOOM_CI_REF is the commit ID. So
# ask the server: release only the commit that is the tip of the branch now.
sha=$(git rev-parse HEAD)
[[ "$sha" =~ ^[0-9a-f]{40}$ ]] || fail "invalid checkout SHA"
ref="${LOOM_CI_REF:-$sha}"
[[ "$(git rev-parse "${ref}^{commit}")" == "$sha" ]] || fail "checkout does not match requested ref"
tip=$(git ls-remote "$(git remote get-url origin)" "refs/heads/${branch}" | cut -f1)
[[ "$tip" == "$sha" ]] || fail "release requires the tip of ${branch} (${branch} is ${tip:-unknown}, this is $sha)"

# Clone credentials and the result signer must not reach build scripts.
if [[ "${HIVE_CI_GIT_USERNAME+x}" == x || "${HIVE_CI_GIT_PASSWORD+x}" == x || "${HIVE_CI_NSEC+x}" == x ]]; then
  fail "Hive CI credentials reached workflow-visible environment"
fi
docker version >/dev/null

tree=$(git rev-parse "HEAD^{tree}")
[[ -f "$WORKFLOW_PATH" ]] || fail "workflow file $WORKFLOW_PATH is not in the checkout"
workflow_digest=$(sha256_of "$WORKFLOW_PATH")
# The build runs in the first image the Dockerfile names. It must be pinned
# by digest, or the same commit could be built in a different environment.
build_image=$(grep -m1 -E '^FROM ' "$dockerfile" | grep -oE 'sha256:[0-9a-f]{64}' || true)
[[ -n "$build_image" ]] || fail "the first FROM in $dockerfile is not pinned by digest"

tag="${IMAGE_TAG_PREFIX:-${branch}}-${sha:0:7}"
image="${IMAGE_REPO}:${tag}"

# The test and SBOM stages are built as images only to copy their reports
# out. They are removed afterwards: the test image alone is several gigabytes
# and one would otherwise stay on the build machine for every release.
work=$(mktemp -d)
containers=()
scratch_images=()
cleanup() {
  for container in "${containers[@]:-}"; do
    [[ -z "$container" ]] || docker rm -f "$container" >/dev/null
  done
  for scratch_image in "${scratch_images[@]:-}"; do
    [[ -z "$scratch_image" ]] || docker image rm -f "$scratch_image" >/dev/null
  done
  rm -rf "$work"
}
trap cleanup EXIT

# 1. Tests. The test stage leaves /report/exit, the suite's exit code,
# /report/summary with its pass=, fail= and skip= counts, and
# /report/failures, which says what failed.
docker build --file "$dockerfile" --target "$test_target" --build-arg GIT_COMMIT="$sha" "$@" \
  --tag "${image}-tests" "$build_context"
scratch_images+=("${image}-tests")
tests_container=$(docker create "${image}-tests" /bin/true)
containers+=("$tests_container")
docker cp "${tests_container}:/report/." "$work/report"
tests_exit=$(cat "$work/report/exit")
tests_passed=$(summary pass)
tests_failed=$(summary fail)
tests_skipped=$(summary skip)
[[ -n "$tests_passed" && -n "$tests_failed" && -n "$tests_skipped" ]] || fail "the test stage left no usable /report/summary"
tests_total=$((tests_passed + tests_failed + tests_skipped))
echo "tests: total=${tests_total} passed=${tests_passed} failed=${tests_failed} skipped=${tests_skipped} exit=${tests_exit}"
if [[ "$tests_exit" != 0 || "$tests_failed" != 0 || "$tests_total" == 0 ]]; then
  cat "$work/report/failures" >&2
  fail "the test suite did not pass; nothing is released"
fi

# 2. The image. A release is one image manifest: BuildKit's own attestations
# would turn the pushed digest into an index of several manifests.
single_manifest=()
if docker buildx version >/dev/null 2>&1; then
  single_manifest=(--provenance=false --sbom=false)
fi
docker build --file "$dockerfile" --build-arg GIT_COMMIT="$sha" "$@" ${single_manifest[@]+"${single_manifest[@]}"} --tag "$image" "$build_context"
docker push "$image"
# The image may carry digests of other repositories; take this one's.
repo_digest=$(docker image inspect --format '{{range .RepoDigests}}{{println .}}{{end}}' "$image" 2>/dev/null | grep -F "${IMAGE_REPO}@" | head -n 1 || true)
digest="${repo_digest##*@}"
if [[ "$digest" == "$repo_digest" ]]; then
  digest=""
fi
if [[ -z "$digest" ]] && docker buildx version >/dev/null 2>&1; then
  digest=$(docker buildx imagetools inspect "$image" --format '{{.Manifest.Digest}}')
fi
[[ "$digest" =~ ^sha256:[0-9a-f]{64}$ ]] || fail "immutable digest unavailable"

# 3. The software bill of materials of exactly that image.
docker build --file "${here}/release-evidence.Dockerfile" --build-arg IMAGE="$image" \
  --tag "${image}-sbom" "$here"
scratch_images+=("${image}-sbom")
sbom_container=$(docker create "${image}-sbom" /bin/true)
containers+=("$sbom_container")
docker cp "${sbom_container}:/sbom.cdx.json" "$work/sbom.cdx.json"
sbom_digest="sha256:$(sha256_of "$work/sbom.cdx.json")"

# 4. The provenance statement: what was built, from what, by which workflow.
cat > "$work/provenance.intoto.json" <<JSON
{"_type":"https://in-toto.io/Statement/v1","predicateType":"https://sharegap.net/hiveci/release-provenance/v2","subject":[{"name":"${IMAGE_REPO}","digest":{"sha256":"${digest#sha256:}"}}],"predicate":{"repo_address":"${REPO_ADDRESS}","ref":"refs/heads/${branch}","commit":"${sha}","tree":"${tree}","workflow":"${WORKFLOW_PATH}","workflow_digest":"${workflow_digest}","build_environment_image_digest":"${build_image}","tests":{"status":"success","total":${tests_total},"passed":${tests_passed},"failed":${tests_failed},"skipped":${tests_skipped}},"sbom_digest":"${sbom_digest}"}}
JSON
provenance_digest="sha256:$(sha256_of "$work/provenance.intoto.json")"

# 5. Both documents are stored beside the image, attached to its digest.
mkdir "$work/attach"
cp "$work/sbom.cdx.json" "$work/provenance.intoto.json" "$work/attach/"
docker_config="${DOCKER_CONFIG:-${HOME:-}/.docker}/config.json"
if [[ -f "$docker_config" ]]; then
  mkdir "$work/attach/.docker"
  cp "$docker_config" "$work/attach/.docker/config.json"
fi
attach_container=$(docker create --env DOCKER_CONFIG=/workspace/.docker "$oras_image" \
  attach --artifact-type application/vnd.cascadia.release-evidence.v1 "${IMAGE_REPO}@${digest}" \
  sbom.cdx.json:application/vnd.cyclonedx+json provenance.intoto.json:application/vnd.in-toto+json)
containers+=("$attach_container")
docker cp "$work/attach/." "${attach_container}:/workspace/"
docker start --attach "$attach_container"

printf 'BAHIA_ARTIFACT={"image_repo":"%s","image_tag":"%s","image_digest":"%s","sbom_digest":"%s","provenance_digest":"%s","build_image":"%s","tests_total":"%s","tests_passed":"%s","tests_failed":"%s","tests_skipped":"%s"}\n' \
  "$IMAGE_REPO" "$tag" "$digest" "$sbom_digest" "$provenance_digest" "$build_image" \
  "$tests_total" "$tests_passed" "$tests_failed" "$tests_skipped"
