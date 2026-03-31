# ─────────────────────────────────────────────────────────────────────────────
#  SmartDrive CV Service — Multi-stage Dockerfile
#
#  Stage 1: builder — compile dlib + face_recognition (slow, cached)
#  Stage 2: runtime — lean image with only what's needed
# ─────────────────────────────────────────────────────────────────────────────

FROM python:3.11-slim as builder

# Build deps for dlib (face_recognition backend)
RUN apt-get update && apt-get install -y --no-install-recommends \
    build-essential \
    cmake \
    libopenblas-dev \
    liblapack-dev \
    libx11-dev \
    libgl1-mesa-glx \
    libglib2.0-0 \
    wget \
    && rm -rf /var/lib/apt/lists/*

WORKDIR /build

COPY requirements.txt .

# Install into a prefix for easy copy
RUN pip install --prefix=/install --no-cache-dir -r requirements.txt


# ─────────────────────────────────────────────────────────────────────────────
#  Runtime stage
# ─────────────────────────────────────────────────────────────────────────────

FROM python:3.11-slim as runtime

# Runtime shared libs
RUN apt-get update && apt-get install -y --no-install-recommends \
    libopenblas0 \
    libgomp1 \
    libgl1-mesa-glx \
    libglib2.0-0 \
    curl \
    && rm -rf /var/lib/apt/lists/*

# Copy installed packages from builder
COPY --from=builder /install /usr/local

# Create non-root user
RUN useradd -m -u 1000 cvworker
WORKDIR /app

# Copy service code
COPY --chown=cvworker:cvworker . .

USER cvworker

# Download dlib face landmarks model on first run (cached by Docker layer)
# Pre-download to avoid runtime delay
RUN python -c "import face_recognition; print('face_recognition OK')" || true

ENV PYTHONUNBUFFERED=1
ENV PYTHONPATH=/app

# Default: run gateway (override in docker-compose)
CMD ["python", "-m", "gateway.main"]

EXPOSE 8000 50051 50052

HEALTHCHECK --interval=30s --timeout=10s --start-period=60s --retries=3 \
    CMD curl -f http://localhost:${GATEWAY_PORT:-8000}/health || exit 1
