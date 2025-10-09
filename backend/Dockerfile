FROM golang:1.21-alpine AS builder

WORKDIR /app

# Install git for go modules if needed
RUN apk add --no-cache git

# Copy go modules
COPY go.mod go.sum ./
RUN go mod download

# Copy source code
COPY . .

# Build binary
RUN go build -o main .

# Run stage
FROM alpine:latest

WORKDIR /app

# Copy binary from builder
COPY --from=builder /app/main .

# Expose port your Go API uses
EXPOSE 8080

# Run
CMD ["./main"]
