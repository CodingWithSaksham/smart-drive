#  SmartDrive CV Service — Multi-stage Dockerfile
#
#  builder — uv resolves uv.lock (dlib compiles here, the slow cached layer)
#  test    — builder + dev deps + source. CI builds this with --target test and
#            runs the suite through services/model/docker-compose.yml.
#  runtime — prod deps only. MUST stay the last stage: compose builds with no
#            target, so whichever stage is last is what the stack runs.

FROM python:3.11-slim AS builder

# Build deps for dlib (face_recognition backend); git because uv.lock sources
# face-recognition-models from a git URL. libgl1 + libglib2.0-0 are runtime
# libs for cv2, which the test stage imports on this same base.
RUN apt-get update && apt-get install -y --no-install-recommends \
  build-essential \
  cmake \
  git \
  libopenblas-dev \
  liblapack-dev \
  libx11-dev \
  libgl1 \
  libglib2.0-0 \
  && rm -rf /var/lib/apt/lists/*

# uv binary, pinned to the floor in pyproject's build-system (uv_build>=0.11.11).
# Dependabot's docker ecosystem bumps this tag.
COPY --from=ghcr.io/astral-sh/uv:0.11.11 /uv /uvx /bin/

ENV UV_COMPILE_BYTECODE=1 \
  UV_LINK_MODE=copy \
  UV_PYTHON_DOWNLOADS=never

WORKDIR /app

# Manifests first so source edits don't invalidate the (slow) dependency layer.
# --no-default-groups: pyproject sets default-groups = "all", so a plain sync
# would drag pytest & co. into the shipped image.
COPY pyproject.toml uv.lock ./
RUN uv sync --frozen --no-default-groups


# ─────────────────────────────────────────────────────────────────────────────
#  Test stage — dev deps + suite. Built by CI, never shipped.
#  No CMD: the compose service supplies the command, same as auth-test.
# ─────────────────────────────────────────────────────────────────────────────

FROM builder AS test

RUN uv sync --frozen --all-groups

COPY . .


# ─────────────────────────────────────────────────────────────────────────────
#  Runtime stage
# ─────────────────────────────────────────────────────────────────────────────

FROM python:3.11-slim AS runtime

# Runtime shared libs
RUN apt-get update && apt-get install -y --no-install-recommends \
  libopenblas0 \
  libgomp1 \
  libgl1 \
  libglib2.0-0 \
  curl \
  && rm -rf /var/lib/apt/lists/*

# Create non-root user
RUN useradd -m -u 1000 cvworker
WORKDIR /app

# Copy service code
COPY --chown=cvworker:cvworker . .

# Same path as in the builder, so the venv's shebangs and pyvenv.cfg stay valid.
COPY --from=builder --chown=cvworker:cvworker /app/.venv /app/.venv

ENV PATH="/app/.venv/bin:$PATH" \
  PYTHONUNBUFFERED=1 \
  PYTHONPATH=/app

USER cvworker

# Default: run gateway (override in docker-compose)
CMD ["python", "-m", "gateway.main"]

EXPOSE 8000 50051 50052

HEALTHCHECK --interval=30s --timeout=10s --start-period=60s --retries=3 \
  CMD curl -f http://localhost:${GATEWAY_PORT:-8000}/health || exit 1
