# syntax=docker/dockerfile:1
# Build stage
# golang:1.27.2-alpine
FROM golang:1.27.2-alpine@sha256:f92b6ef800e499660581efdabdf25d9d817a9d124eaf900924f0504e7e27e12d AS builder

RUN apk add --no-cache git ca-certificates

WORKDIR /src

ARG GOPROXY=https://proxy.golang.org,direct
ENV GOPROXY=${GOPROXY}

COPY go.mod go.sum ./
# go.mod replaces fiatjaf.com/nostr with the patched copy in third_party/nostr
# (see third_party/nostr/BAHIA_PATCHES.md). `go mod download` reads the
# replacement's go.mod, so it must exist before this step; the sources arrive
# with `COPY . .` below.
COPY third_party/nostr/go.mod third_party/nostr/go.sum ./third_party/nostr/
RUN go mod download

COPY . .

ARG VERSION_BASE=0.1.0
ARG GIT_COMMIT=dev
ARG VERSION=
RUN VERSION_VALUE="${VERSION:-${VERSION_BASE}-${GIT_COMMIT}}" && \
    CGO_ENABLED=0 GOOS=linux go build \
    -ldflags "-X github.com/openagentsinc/bahia/internal/version.Base=${VERSION_BASE} -X github.com/openagentsinc/bahia/internal/version.Commit=${GIT_COMMIT} -X github.com/openagentsinc/bahia/internal/version.Full=${VERSION_VALUE}" \
    -o /bin/bahia-server ./cmd/server

RUN VERSION_VALUE="${VERSION:-${VERSION_BASE}-${GIT_COMMIT}}" && \
    CGO_ENABLED=0 GOOS=linux go build \
    -ldflags "-X github.com/openagentsinc/bahia/internal/version.Base=${VERSION_BASE} -X github.com/openagentsinc/bahia/internal/version.Commit=${GIT_COMMIT} -X github.com/openagentsinc/bahia/internal/version.Full=${VERSION_VALUE}" \
    -o /bin/bahia ./cmd/cli

RUN VERSION_VALUE="${VERSION:-${VERSION_BASE}-${GIT_COMMIT}}" && \
    CGO_ENABLED=0 GOOS=linux go build \
    -ldflags "-X github.com/openagentsinc/bahia/internal/version.Base=${VERSION_BASE} -X github.com/openagentsinc/bahia/internal/version.Commit=${GIT_COMMIT} -X github.com/openagentsinc/bahia/internal/version.Full=${VERSION_VALUE}" \
    -o /bin/fips-bahia-bridge ./cmd/fips-bahia-bridge

RUN VERSION_VALUE="${VERSION:-${VERSION_BASE}-${GIT_COMMIT}}" && \
    CGO_ENABLED=0 GOOS=linux go build \
    -ldflags "-X github.com/openagentsinc/bahia/internal/version.Base=${VERSION_BASE} -X github.com/openagentsinc/bahia/internal/version.Commit=${GIT_COMMIT} -X github.com/openagentsinc/bahia/internal/version.Full=${VERSION_VALUE}" \
    -o /bin/openclaw-soulfactory-sidecar ./cmd/openclaw-soulfactory-sidecar

RUN VERSION_VALUE="${VERSION:-${VERSION_BASE}-${GIT_COMMIT}}" && \
    CGO_ENABLED=0 GOOS=linux go build \
    -ldflags "-X github.com/openagentsinc/bahia/internal/version.Base=${VERSION_BASE} -X github.com/openagentsinc/bahia/internal/version.Commit=${GIT_COMMIT} -X github.com/openagentsinc/bahia/internal/version.Full=${VERSION_VALUE}" \
    -o /bin/openclaw-soulfactory-control ./cmd/openclaw-soulfactory-control

RUN VERSION_VALUE="${VERSION:-${VERSION_BASE}-${GIT_COMMIT}}" && \
    CGO_ENABLED=0 GOOS=linux go build \
    -ldflags "-X github.com/openagentsinc/bahia/internal/version.Base=${VERSION_BASE} -X github.com/openagentsinc/bahia/internal/version.Commit=${GIT_COMMIT} -X github.com/openagentsinc/bahia/internal/version.Full=${VERSION_VALUE}" \
    -o /bin/bahia-event-archive ./cmd/bahia-event-archive

# The DNS agent is deployed as a host systemd binary rather than a container.
# Building it into the same provenance-labelled image gives operators one
# canonical artifact from which to extract the exact matching binary instead of
# compiling an unversioned copy on the resolver host.
RUN VERSION_VALUE="${VERSION:-${VERSION_BASE}-${GIT_COMMIT}}" && \
    CGO_ENABLED=0 GOOS=linux go build \
    -ldflags "-X github.com/openagentsinc/bahia/internal/version.Base=${VERSION_BASE} -X github.com/openagentsinc/bahia/internal/version.Commit=${GIT_COMMIT} -X github.com/openagentsinc/bahia/internal/version.Full=${VERSION_VALUE}" \
    -o /bin/bahia-dns-agent ./cmd/bahia-dns-agent

RUN VERSION_VALUE="${VERSION:-${VERSION_BASE}-${GIT_COMMIT}}" && \
    CGO_ENABLED=0 GOOS=linux go build \
    -ldflags "-X github.com/openagentsinc/bahia/internal/version.Base=${VERSION_BASE} -X github.com/openagentsinc/bahia/internal/version.Commit=${GIT_COMMIT} -X github.com/openagentsinc/bahia/internal/version.Full=${VERSION_VALUE}" \
    -o /bin/metiq-signet-enrollment ./cmd/metiq-signet-enrollment

RUN VERSION_VALUE="${VERSION:-${VERSION_BASE}-${GIT_COMMIT}}" && \
    CGO_ENABLED=0 GOOS=linux go build \
    -ldflags "-X github.com/openagentsinc/bahia/internal/version.Base=${VERSION_BASE} -X github.com/openagentsinc/bahia/internal/version.Commit=${GIT_COMMIT} -X github.com/openagentsinc/bahia/internal/version.Full=${VERSION_VALUE}" \
    -o /bin/soulfactory-runtime-validate ./cmd/soulfactory-runtime-validate

RUN VERSION_VALUE="${VERSION:-${VERSION_BASE}-${GIT_COMMIT}}" && \
    CGO_ENABLED=0 GOOS=linux go build \
    -ldflags "-X github.com/openagentsinc/bahia/internal/version.Base=${VERSION_BASE} -X github.com/openagentsinc/bahia/internal/version.Commit=${GIT_COMMIT} -X github.com/openagentsinc/bahia/internal/version.Full=${VERSION_VALUE}" \
    -o /bin/bahia-relay ./cmd/relay

# The identity-compromise recovery CLI must run from the exact immutable
# release image during the staging rehearsal and live cutover; side-loading
# or separately compiled copies invalidate the staging gate.
RUN VERSION_VALUE="${VERSION:-${VERSION_BASE}-${GIT_COMMIT}}" && \
    CGO_ENABLED=0 GOOS=linux go build \
    -ldflags "-X github.com/openagentsinc/bahia/internal/version.Base=${VERSION_BASE} -X github.com/openagentsinc/bahia/internal/version.Commit=${GIT_COMMIT} -X github.com/openagentsinc/bahia/internal/version.Full=${VERSION_VALUE}" \
    -o /bin/bahia-recover ./cmd/bahia-recover

# Test stage: built only by the release workflow (scripts/hive-release.sh).
# It leaves /report/exit (the suite's exit code), /report/summary (pass=,
# fail= and skip= counts) and /report/failures (what failed, with its output)
# for the release to report; the workflow does not release when the suite did
# not pass.
FROM builder AS test
# The suite runs scripts with bash, envsubst and python3, and as an ordinary
# user: root ignores the file permissions some tests rely on.
# A CI checkout may not be readable by other users, so that user is given
# the stage's own copy of the source.
RUN apk add --no-cache bash gettext python3 && adduser -D -u 10001 tester && \
    mkdir /report && chown -R tester /report /src
USER tester
ENV GOCACHE=/tmp/go-build GOFLAGS=-buildvcs=false
# The tests keep their temporary files in memory. Many of them write small
# on-disk stores that sync on every write, and on a build machine's disk a
# sync can take hundreds of milliseconds: a test that takes one second
# elsewhere took eighty there, and tests that must finish within a deadline
# failed, a different handful each release. The go command's own build files
# are several gigabytes and stay on disk (GOTMPDIR). A test takes its
# temporary directory from GOTMPDIR too when it is set, so each test binary
# is started without it.
RUN --mount=type=tmpfs,target=/tmp/tests \
    (mkdir -p /tmp/go-work && GOTMPDIR=/tmp/go-work CGO_ENABLED=0 go test -count=1 -json \
        -exec 'env -u GOTMPDIR TMPDIR=/tmp/tests' ./... > /report/tests.json; echo $? > /report/exit); \
    python3 scripts/go-test-report.py /report/tests.json /report && rm -rf "$GOCACHE" /tmp/go-work

# Runtime stage
# alpine:3.24
FROM alpine:3.24@sha256:294b683cb724975bec92580e1e685676bd4b50bda910ddb8c51d4cabeaec77e6

ARG GIT_COMMIT=dev
ARG BUILD_DATE=unknown
ARG RELAY_FLOOD_GUARD=2026-09-15-v1

LABEL org.opencontainers.image.source="https://github.com/openagentsinc/bahia" \
      org.opencontainers.image.revision="${GIT_COMMIT}" \
      org.opencontainers.image.created="${BUILD_DATE}" \
      io.cascadia.bahia.relay-flood-guard="${RELAY_FLOOD_GUARD}"

ARG VERSION_BASE=0.1.0
ARG GIT_COMMIT=dev
ARG VERSION=0.1.0-dev
LABEL org.opencontainers.image.source="https://github.com/openagentsinc/bahia" \
      org.opencontainers.image.revision="${GIT_COMMIT}" \
      org.opencontainers.image.version="${VERSION}"

RUN apk add --no-cache ca-certificates tzdata wget && \
    addgroup -S docker && \
    adduser -S -G docker bahia && \
    mkdir -p /var/lib/bahia/daemon /var/lib/bahia/relay-sidecar /var/lib/bahia/nostr-archive && \
    chown -R bahia:docker /var/lib/bahia

USER bahia

COPY --from=builder /bin/bahia-server /usr/local/bin/bahia-server
COPY --from=builder /bin/bahia /usr/local/bin/bahia
COPY --from=builder /bin/bahia-relay /usr/local/bin/bahia-relay
COPY --from=builder /bin/bahia-recover /usr/local/bin/bahia-recover
COPY --from=builder /bin/fips-bahia-bridge /usr/local/bin/fips-bahia-bridge
COPY --from=builder /bin/openclaw-soulfactory-sidecar /usr/local/bin/openclaw-soulfactory-sidecar
COPY --from=builder /bin/openclaw-soulfactory-control /usr/local/bin/openclaw-soulfactory-control
COPY --from=builder /bin/bahia-event-archive /usr/local/bin/bahia-event-archive
COPY --from=builder /bin/bahia-dns-agent /usr/local/bin/bahia-dns-agent
COPY --from=builder /bin/metiq-signet-enrollment /usr/local/bin/metiq-signet-enrollment
COPY --from=builder /bin/soulfactory-runtime-validate /usr/local/bin/soulfactory-runtime-validate

EXPOSE 8080 3334

ENTRYPOINT ["bahia-server"]
