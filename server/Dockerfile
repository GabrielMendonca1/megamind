FROM --platform=$BUILDPLATFORM golang:1.26.3-alpine AS builder
ARG TARGETARCH
ARG MEGAMIND_COMMIT=dev
ARG MEGAMIND_BUILT_AT=dev
WORKDIR /app
RUN apk add --no-cache ca-certificates && update-ca-certificates
COPY go.mod go.sum ./
RUN go mod download
COPY . ./
RUN CGO_ENABLED=0 GOOS=linux GOARCH=$TARGETARCH GOGC=75 go build -p 2 -ldflags "-w -s -X github.com/henrygd/beszel/internal/megamind.buildCommit=${MEGAMIND_COMMIT:-dev} -X github.com/henrygd/beszel/internal/megamind.builtAt=${MEGAMIND_BUILT_AT:-dev}" -o /beszel ./internal/cmd/hub

FROM scratch AS hub
COPY --from=builder /beszel /
COPY --from=builder /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/
VOLUME ["/beszel_data"]
EXPOSE 8090
ENTRYPOINT ["/beszel"]
CMD ["serve", "--http=0.0.0.0:8090"]
