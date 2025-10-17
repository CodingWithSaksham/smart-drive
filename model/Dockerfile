FROM python:3.13-slim

# Environment settings
ENV PYTHONDONTWRITEBYTECODE=1 \
  PYTHONUNBUFFERED=1 \
  PIP_NO_CACHE_DIR=1

WORKDIR /app

# Copy dependencies and install
COPY requirements.txt .
RUN pip install pip==25.2 && \
  pip install -r requirements.txt && \
  pip install gunicorn==23.0.0

# Copy project files
COPY . .

# Expose port
EXPOSE 5000

# Run with Gunicorn + Uvicorn workers
CMD ["gunicorn", "main:app", "-k", "uvicorn.workers.UvicornWorker", "--workers", "5", "-b", "0.0.0.0:5000"]
