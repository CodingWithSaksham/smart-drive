FROM golang:1.26-alpine AS builder

RUN apk add --no-cache git

WORKDIR /app

COPY go.mod go.sum ./
RUN go mod download

COPY . .
RUN CGO_ENABLED=0 GOOS=linux go build -ldflags="-s -w" -o server ./cmd/api

FROM gcr.io/distroless/static-debian12

WORKDIR /
COPY --from=builder /app/server /server

USER nonroot:nonroot

EXPOSE 8084

ENTRYPOINT ["/server"]
