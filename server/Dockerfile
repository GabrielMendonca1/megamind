FROM --platform=$BUILDPLATFORM golang:1.26.3-alpine AS builder
ARG TARGETARCH
ARG MEGAMIND_COMMIT=dev
ARG MEGAMIND_BUILT_AT=dev
WORKDIR /app
RUN apk add --no-cache ca-certificates && mkdir -p /new/data /new/tmp && chmod 1777 /new/tmp
COPY go.mod go.sum ./
RUN go mod download
COPY . ./
RUN CGO_ENABLED=0 GOOS=linux GOARCH=$TARGETARCH GOGC=75 go build -p 2 -ldflags "-w -s -X github.com/henrygd/beszel/internal/megamind.buildCommit=${MEGAMIND_COMMIT:-dev} -X github.com/henrygd/beszel/internal/megamind.builtAt=${MEGAMIND_BUILT_AT:-dev}" -o /new/megamind ./cmd/megamind

FROM scratch
COPY --from=builder /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/
COPY --from=builder --chown=10001:10001 /new /
USER 10001:10001
ENV MEGAMIND_DATA=/data MEGAMIND_LISTEN=0.0.0.0:8090
VOLUME ["/data"]
EXPOSE 8090
HEALTHCHECK --interval=30s --timeout=5s --start-period=30s CMD ["/megamind", "health"]
ENTRYPOINT ["/megamind"]
CMD ["serve"]
