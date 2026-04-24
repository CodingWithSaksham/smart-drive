FROM golang:1.25-alpine AS builder

# Install git for fetching dependencies if necessary
RUN apk add --no-cache git

WORKDIR /app

# Cache dependencies
COPY go.mod go.sum ./
RUN go mod download

# Copy source and build
COPY . .
RUN CGO_ENABLED=0 GOOS=linux go build -ldflags="-s -w" -o server ./cmd/api/main.go

FROM gcr.io/distroless/static-debian12

WORKDIR /

# Copy only the binary from the builder
COPY --from=builder /app/server /server

# Use a non-root user (provided by distroless) for security
USER nonroot:nonroot

EXPOSE 8081

ENTRYPOINT ["/server"]
