# keep the Go version in sync with .github/workflows/ci.yaml
FROM golang:1.27.4-alpine AS builder
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/chatbot ./cmd/chatbot

FROM alpine:3.22
# CA certificates for api.anthropic.com
RUN apk add --no-cache ca-certificates \
 && addgroup -S -g 10001 app && adduser -S -u 10001 -G app app
COPY --from=builder /out/chatbot /chatbot
USER 10001:10001
EXPOSE 8090
ENTRYPOINT ["/chatbot"]
