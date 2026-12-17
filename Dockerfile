# keep the Go version in sync with .github/workflows/ci.yaml
# build on the runner's own platform and cross-compile: no emulated Go build
FROM --platform=$BUILDPLATFORM golang:1.27.5-alpine AS builder
ARG TARGETOS TARGETARCH
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -trimpath -ldflags="-s -w" -o /out/chatbot ./cmd/chatbot

FROM alpine:3.25
# CA certificates for api.anthropic.com
RUN apk add --no-cache ca-certificates \
 && addgroup -S -g 10001 app && adduser -S -u 10001 -G app app
COPY --from=builder /out/chatbot /chatbot
USER 10001:10001
EXPOSE 8090
ENTRYPOINT ["/chatbot"]
