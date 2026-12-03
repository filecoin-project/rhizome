# syntax=docker/dockerfile:1
ARG GO_VERSION=1.27.4
FROM golang:${GO_VERSION}-bookworm AS build
WORKDIR /src

COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod go mod download
COPY cmd/ ./cmd/
COPY internal/ ./internal/
RUN --mount=type=cache,target=/go/pkg/mod --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 go build -trimpath -o /out/rhizome ./cmd/rhizome

FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /out/rhizome /rhizome
USER 65532:65532
EXPOSE 8080
ENTRYPOINT ["/rhizome"]
CMD ["serve"]
