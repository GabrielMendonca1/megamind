FROM golang:1.26.3-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY *.go schema.sql ./
COPY mm-install/ ./mm-install/
COPY web/ ./web/
RUN CGO_ENABLED=0 go build -trimpath -o /control .

FROM alpine:3.23
RUN apk add --no-cache ca-certificates && adduser -D -u 10001 control \
    && install -d -m 0750 -o control -g control /data /run/control
COPY --from=build /control /usr/local/bin/control
USER control
ENTRYPOINT ["control"]
CMD ["serve"]
