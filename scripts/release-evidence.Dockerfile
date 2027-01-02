# syntax=docker/dockerfile:1
# Writes the software bill of materials of a built image. Used only by
# scripts/hive-release.sh: IMAGE is the image that was just built.
ARG IMAGE
# anchore/syft:v1.33.0
FROM anchore/syft@sha256:f94e5d9fce1f2278491a8e3a63bd5f6ddb81fdfdbb8bf7a1637565c1d5344357 AS syft

FROM ${IMAGE} AS subject

FROM syft AS scan
COPY --from=subject / /subject
RUN ["/syft", "scan", "dir:/subject", "--output", "cyclonedx-json=/sbom.cdx.json"]

FROM scratch
COPY --from=scan /sbom.cdx.json /sbom.cdx.json
