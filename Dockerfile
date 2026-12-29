FROM golang:1.26.8-alpine AS builder

WORKDIR /build

RUN apk add --no-cache git

COPY go.mod go.sum ./
RUN go mod download

COPY . .
RUN --mount=type=cache,target=/root/.cache/go-build CGO_ENABLED=0 GOOS=linux go build -ldflags="-s -w" -o webssh .

FROM alpine:3.23

WORKDIR /app

RUN apk add --no-cache ca-certificates tzdata git iproute2 docker-cli docker-cli-compose && \
    cp /usr/share/zoneinfo/Asia/Shanghai /etc/localtime && \
    echo "Asia/Shanghai" > /etc/timezone

COPY --from=builder /build/webssh /app/webssh

EXPOSE 8008

ENTRYPOINT ["/app/webssh"]
