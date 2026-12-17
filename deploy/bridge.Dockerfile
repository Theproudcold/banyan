# syntax=docker/dockerfile:1
FROM golang:1.26-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY cmd/ ./cmd/
COPY internal/ ./internal/
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/banyan ./cmd/banyan && mkdir /out/certs

FROM scratch
COPY --from=build /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY --from=build /out/banyan /banyan
COPY --from=build --chown=65532:65532 /out/certs /data
USER 65532:65532
EXPOSE 8443 9443
ENTRYPOINT ["/banyan","bridge","--listen=:8443","--cert-cache=/data"]
