FROM golang:1.27-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /harmonia ./cmd/harmonia

FROM build AS test
RUN apk add --no-cache ffmpeg build-base
RUN go test -race -cover ./... && go vet ./...

FROM alpine:3.23
RUN apk add --no-cache ffmpeg ca-certificates tzdata && mkdir -p /data /cache/artwork /cache/transcoding /cache/waveforms
COPY --from=build /harmonia /usr/local/bin/harmonia
COPY docker-healthcheck.sh /usr/local/bin/docker-healthcheck.sh
ENV HARMONIA_DATA=/data HARMONIA_CACHE=/cache HARMONIA_LISTEN=:8090
VOLUME ["/data", "/cache"]
EXPOSE 8090
HEALTHCHECK --interval=30s --timeout=3s CMD ["/bin/sh", "/usr/local/bin/docker-healthcheck.sh"]
ENTRYPOINT ["harmonia"]
