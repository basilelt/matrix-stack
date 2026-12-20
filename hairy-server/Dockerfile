FROM golang:1.26-bookworm AS build
ENV CGO_ENABLED=0 GOEXPERIMENT=jsonv2
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY *.go ./
RUN go vet ./... && go build -trimpath -ldflags="-s -w" -o /hairy-server .

FROM build AS test
RUN apt-get update && apt-get install -y --no-install-recommends ffmpeg \
    && rm -rf /var/lib/apt/lists/*
CMD ["go", "test", "-count=1", "-v", "./..."]

FROM alpine:3.22
RUN apk add --no-cache ffmpeg ca-certificates tzdata \
    && adduser -D -u 10001 hairy \
    && mkdir -p /app/data && chown hairy /app/data
COPY --from=build /hairy-server /usr/local/bin/hairy-server
WORKDIR /app
USER hairy
ENTRYPOINT ["hairy-server", "-config", "/app/config.json"]
