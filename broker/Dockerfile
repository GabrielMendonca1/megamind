FROM golang:1.26-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY *.go ./
COPY web ./web
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /megamind-broker .

FROM alpine:3.23
RUN apk add --no-cache ca-certificates && addgroup -g 10001 broker && \
    adduser -D -u 10001 -G broker broker && mkdir /data && chown broker:broker /data
COPY --from=build /megamind-broker /usr/local/bin/megamind-broker
USER 10001:10001
ENV BROKER_LISTEN=0.0.0.0:8790 BROKER_DB=/data/broker.sqlite
VOLUME ["/data"]
EXPOSE 8790
ENTRYPOINT ["/usr/local/bin/megamind-broker"]
