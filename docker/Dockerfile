# One Dockerfile for all three binaries — pass --build-arg SERVICE=manager,
# activator, or echo. They're identical static Go builds, so three near-copies
# of this file would just be three things to keep in sync.
#
# Final image is distroless/static:nonroot: no shell, no package manager,
# nothing for an attacker to pivot through, and it runs as a non-root UID by
# default. CGO off so the binary is static and needs no libc.

ARG GO_VERSION=1.24

FROM golang:${GO_VERSION}-alpine AS build
ARG SERVICE
WORKDIR /src

# Cache the module download layer separately from the source.
COPY go.mod go.sum ./
RUN go mod download

COPY . .
# -trimpath for reproducible builds; -ldflags to strip the symbol table/DWARF so
# the image is smaller and there's less to leak.
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" \
    -o /out/app ./cmd/${SERVICE}

FROM gcr.io/distroless/static:nonroot
WORKDIR /
COPY --from=build /out/app /app
USER nonroot:nonroot
ENTRYPOINT ["/app"]
