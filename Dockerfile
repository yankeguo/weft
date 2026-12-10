# syntax=docker/dockerfile:1

FROM --platform=$BUILDPLATFORM golang:1.27-alpine AS builder

WORKDIR /src

COPY go.mod go.sum ./
RUN go mod download

COPY cmd/ ./cmd/
COPY internal/ ./internal/

ARG FETCH_MODELSDEV=true
ARG MODELSDEV_REFRESH=""
RUN if [ "${FETCH_MODELSDEV}" = "true" ]; then \
      : "${MODELSDEV_REFRESH}" && go generate ./internal/modelsdev; \
    fi

ARG TARGETOS=linux
ARG TARGETARCH
ARG VERSION=0.1.0
RUN CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} \
    go build -trimpath \
    -ldflags="-s -w -X github.com/yankeguo/weft/internal/cli.DefaultVersion=${VERSION}" \
    -o /out/weft ./cmd/weft

FROM alpine:3

RUN apk add --no-cache ca-certificates tzdata

COPY --from=builder /out/weft /usr/local/bin/weft

WORKDIR /weft
VOLUME ["/weft/data"]

ENTRYPOINT ["/usr/local/bin/weft"]
