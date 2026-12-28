# Pinned by digest for reproducible builds and supply-chain hardening.
# Tag/digest pair as of resolution: golang:1.26.12 (multi-arch index digest;
# 1.26.8 carried 8 fixable HIGH stdlib CVEs — CVE-2026-111943, -78667, -78669,
# -97031, -97044, -97048, -97049, -97053 — all fixed in 1.26.12). Bump via
# Dependabot's docker ecosystem.
# The official golang images bake GOTOOLCHAIN=local, which makes the image
# build ignore go.mod's toolchain directive and enforce only its `go`
# directive — so a stale builder pin fails the build loudly instead of
# silently shipping an older toolchain.
FROM golang:1.26.12@sha256:32e4116251cf38ec753a68834050bf4c973d3fd6678ffc02a0d932d1bcd4b0f3 AS builder
WORKDIR /workspace

COPY go.mod go.sum* ./
RUN go mod download

COPY main.go cache_scope.go ./
COPY api/ api/
COPY controllers/ controllers/
COPY internal/ internal/

RUN CGO_ENABLED=0 GOOS=linux go build -a -ldflags="-s -w" -o manager .

# Pinned by digest. The `nonroot` tag floats; Dependabot will surface bumps.
FROM gcr.io/distroless/static:nonroot@sha256:e3f945647ffb95b5839c07038d64f9811adf17308b9121d8a2b87b6a22a80a39
WORKDIR /
COPY --from=builder /workspace/manager /manager
USER 65532:65532
ENTRYPOINT ["/manager"]
