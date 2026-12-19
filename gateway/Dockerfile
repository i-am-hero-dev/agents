# Sandbox gateway image. Build from the repo root:
#   docker build -f gateway/Dockerfile -t agents/gateway:dev .
FROM golang:1.27-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /cag-gateway ./cmd/cag-gateway

FROM gcr.io/distroless/static:nonroot
COPY --from=build /cag-gateway /cag-gateway
USER 65532:65532
EXPOSE 3128
ENTRYPOINT ["/cag-gateway"]
