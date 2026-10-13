#  Face-recognition service — two stages, so the dlib toolchain never ships.
#
#  builder — uv resolves uv.lock here. This is where the expensive layers live:
#            cmake and build-essential compile dlib from its sdist, and git
#            clones face_recognition_models, which pyproject sources from a URL.
#  runtime — the locked dependencies and the service code only.
#
#  One image runs both processes: the API by the CMD below, the worker through
#  the command override in docker-compose.yml.

FROM python:3.11-slim AS builder

# dlib's build dependencies, mirroring services/model (the other service in this
# repo that compiles it). git is here because uv.lock sources
# face-recognition-models from a git URL.
RUN apt-get update && apt-get install -y --no-install-recommends \
  build-essential \
  cmake \
  git \
  libopenblas-dev \
  liblapack-dev \
  libx11-dev \
  && rm -rf /var/lib/apt/lists/*

# The uv binary, at the version this lock was resolved with.
COPY --from=ghcr.io/astral-sh/uv:0.11.11 /uv /uvx /bin/

ENV UV_COMPILE_BYTECODE=1 \
  UV_LINK_MODE=copy \
  UV_PYTHON_DOWNLOADS=never

WORKDIR /app

# Manifests first, so editing the service does not invalidate the dlib layer.
# --no-default-groups: pyproject sets default-groups = "all", so a plain sync
# would pull pytest & co. into the shipped image.
COPY pyproject.toml uv.lock ./
RUN uv sync --frozen --no-default-groups


FROM python:3.11-slim AS runtime

# Runtime dependencies of the compiled wheels: OpenBLAS and the OpenMP runtime
# dlib links against, libX11 because the dlib sdist builds its GUI sources
# whether or not anything here opens a window, and libpq because pyproject takes
# psycopg's pure-Python implementation, which loads it with ctypes. opencv-
# python-headless is a manylinux wheel and carries its own libraries.
RUN apt-get update && apt-get install -y --no-install-recommends \
  libopenblas0 \
  libgomp1 \
  libx11-6 \
  libpq5 \
  && rm -rf /var/lib/apt/lists/*

RUN useradd -m -u 1000 appuser
WORKDIR /app
# WORKDIR creates /app root-owned, and COPY --chown sets the ownership of what
# it copies, not of the directory it copies into — so without this /app itself
# refuses a write from the user the containers run as.
RUN chown appuser:appuser /app

COPY --chown=appuser:appuser . .
# Same path as in the builder, so the venv's shebangs and pyvenv.cfg stay valid.
COPY --from=builder --chown=appuser:appuser /app/.venv /app/.venv

ENV PATH="/app/.venv/bin:$PATH" \
  PYTHONUNBUFFERED=1 \
  PYTHONPATH=/app

USER appuser

# The API. `python worker.py` overrides this for the worker container.
EXPOSE 8000
CMD ["uvicorn", "main:app", "--host", "0.0.0.0", "--port", "8000"]
