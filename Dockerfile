FROM golang:1.27.5-alpine3.24@sha256:73ccbb50bd7aee45389a12248d61e76f144a841429551fd6208201b535b09868 AS base
RUN apk add --no-cache gcc musl-dev git
WORKDIR /app
COPY go.mod go.sum ./
RUN go mod download

# ── test stage ──────────────────────────────────────────
# Runs the whole short suite unless TEST_SHARD names one part of it.
FROM base AS test
ARG TEST_SHARD=1/1
COPY . .
RUN sh .github/scripts/test-shard.sh image "$TEST_SHARD" ./... ./.github/scripts/testreport > /tmp/packages
RUN CGO_ENABLED=1 go test -short -count=1 -race $(cat /tmp/packages)

# ── lint stage ──────────────────────────────────────────
FROM base AS lint
RUN go install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.15.0
COPY . .
RUN go vet ./... ./.github/scripts/testreport
RUN golangci-lint run --config=.golangci.yml ./... ./.github/scripts/testreport

# ── builder stage ───────────────────────────────────────
# Compiles on the build host for the requested target, so a foreign architecture
# is never emulated. The dependency walk uses the same target as the build.
FROM --platform=$BUILDPLATFORM golang:1.27.5-alpine3.24@sha256:73ccbb50bd7aee45389a12248d61e76f144a841429551fd6208201b535b09868 AS build-base
RUN apk add --no-cache git
ENV GOTOOLCHAIN=local
WORKDIR /app
COPY go.mod go.sum ./
RUN go mod download

FROM build-base AS builder
ARG TARGETOS
ARG TARGETARCH
COPY . .
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -o /bin/server ./cmd/server
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH sh .github/scripts/third-party-licenses.sh ./cmd/server /licenses

# Derive the expected notices from the source and pinned toolchain in a
# separate build. The OCI archive supplies only the image being checked.
FROM build-base AS verify-runtime
COPY . .
RUN --mount=type=bind,from=runtime-output,target=/image \
    sh .github/scripts/image-check.sh /image/runtime-image.tar

# ── final runtime image (minimal) ───────────────────────
# Stays on the target platform so its packages and user are installed for it.
FROM alpine:3.25.0@sha256:69447917796609cfd4bc55d0e4989e311549510ca3c5ee4eb768e25dce5f78bc AS runtime
RUN apk add --no-cache ca-certificates tzdata && addgroup -S -g 10001 app && adduser -S -u 10001 -G app app && mkdir -m 0755 /usr/share/quarry-rag
WORKDIR /app
COPY --from=builder /bin/server /app/server
COPY --from=builder /licenses /usr/share/licenses/quarry-rag
COPY LICENSE /usr/share/licenses/quarry-rag/LICENSE
# The files of the local stack that fit this version of the image. One command prints
# a file: docker run --rm --entrypoint cat <image> /usr/share/quarry-rag/<file>
# The directory exists already, because COPY would give a new one the mode of the files.
COPY --chmod=0644 docker-compose.local.yml docker-compose.tika.yml docker-compose.tika.json /usr/share/quarry-rag/
USER 10001:10001
EXPOSE 8081
ENTRYPOINT ["/app/server"]
