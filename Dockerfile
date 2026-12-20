# Build Stage
#
# For reproducible builds pin the base image to a specific digest (sha256).
# You can override the image at build time with a digest, e.g.:
#   docker build --build-arg GOLANG_IMAGE=golang@sha256:<digest> .
# Default uses the tag for local convenience; replace with a digest for CI.
ARG GOLANG_IMAGE=golang@sha256:8a75a689dd0c842764e6df05ff6d8a06fd2c2824f3668352f747bef28e6b39fa
# checkov:skip=CKV_DOCKER_7: builder image is pinned by digest, not a floating tag
FROM ${GOLANG_IMAGE} AS builder

# Install git and SSL certs (Safety first for go mod download)
# Versions are parameterized via build args for auditability. Leave empty
# to install the distro's current package; provide a value to pin.
ARG ALPINE_GIT_VERSION=""
ARG ALPINE_CA_CERTS_VERSION=""
RUN apk add --no-cache \
	git${ALPINE_GIT_VERSION:+=${ALPINE_GIT_VERSION}} \
	ca-certificates${ALPINE_CA_CERTS_VERSION:+=${ALPINE_CA_CERTS_VERSION}}

WORKDIR /app

# Cache dependencies
COPY go.mod go.sum ./
RUN go mod download

# Build the binary
COPY . .
# -ldflags="-s -w" strips debug symbols to reduce binary size
ARG VERSION=dev
RUN CGO_ENABLED=0 GOOS=linux go build -ldflags="-s -w -X main.Version=${VERSION}" -o dockhand ./cmd/dockhand \
	&& mkdir -p /state-dir

# Prepare the state directory in the builder stage
# (Distroless has no 'mkdir' or 'chown' commands)

# Final Stage (Distroless)
# For reproducible builds pin to a digest. Override the FROM line in CI if
# you need a different image; keep an explicit non-latest tag here so
# scanners can validate the base image is not `latest` or empty.
FROM gcr.io/distroless/static-debian12@sha256:2b7c93f6d6648c11f0e80a48558c8f77885eb0445213b8e69a6a0d7c89fc6ae4


# Copy the binary
COPY --from=builder /app/dockhand /app/dockhand

# Copy the empty state directory with correct ownership
COPY --from=builder --chown=nonroot:nonroot /state-dir /var/lib/dockhand

# Set the environment variable to use this directory
ENV DOCKHAND_STATE_DIR=/var/lib/dockhand

# Drop root privileges completely (distroless "nonroot" is uid/gid 65532;
# numeric IDs are resolvable even without /etc/passwd on the host).
USER 65532:65532

# Health check: the binary checks the metrics endpoint when enabled, or the
# state directory otherwise (distroless has no shell, so exec form is required).
HEALTHCHECK --interval=60s --timeout=5s --start-period=30s --retries=3 \
	CMD ["/app/dockhand", "--healthcheck"]

ENTRYPOINT ["/app/dockhand"]