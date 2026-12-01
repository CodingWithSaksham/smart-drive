# SmartDrive — find your event photos by face

SmartDrive (shown to users as **Saturnalia Photos**) gives each attendee of an event the
photographs they appear in. An organiser uploads the photos once, an attendee registers one photo
of their face, and a background worker matches the two.

## Features

- Google sign-in, RS256 access tokens with rotating refresh tokens, `user` and `admin` roles
- Bulk uploads straight from the browser to S3-compatible storage through presigned URLs, with
  duplicate detection by SHA-256 and in-browser conversion of HEIC, AVIF, TIFF and RAW
- Asynchronous face matching over SQS, with dead-letter queues
- A user who registers after an event still gets its photos
- No registration photograph is kept, only a 128-dimensional face vector

## Architecture

```mermaid
flowchart LR
  B[Browser] -->|HTTPS| C[Load balancer + Caddy]
  C --> F[Frontend<br/>React, Bun]
  C -->|/api/auth| A[auth-service<br/>Go, Fiber]
  C -->|/api/events| E[event-service<br/>Go, Fiber]
  C -->|/api/faces| API[Face API<br/>FastAPI]
  B -->|presigned PUT| S[(B2 / S3)]
  E -->|job| Q[[SQS job queue]]
  API -->|scan request| Q
  Q --> W[Face worker<br/>dlib]
  W -->|result| R[[SQS results queue]]
  R --> E
  W -->|read photo| S
  A & E --> P[(PostgreSQL)]
  A & E --> V[(Redis / Valkey)]
  API & W --> PV[(PostgreSQL + pgvector)]
```

On AWS both databases are one RDS instance.

| Path | Contents |
|---|---|
| `services/auth-service` | OAuth, tokens, JWKS ([README](services/auth-service/README.md)) |
| `services/event-service` | Events, uploads, matches ([README](services/event-service/README.md)) |
| `services/face-recognition` | Registration API and matching worker ([README](services/face-recognition/README.md)) |
| `frontend` | Web app and admin upload page |
| `caddy` | Reverse proxy routes |
| `infra/terraform` | AWS resources ([deployment guide](infra/README.md)) |

## Run locally

Needs Docker with Compose, and a Google OAuth client whose authorised redirect URI is
`https://localhost/api/auth/v1/oauth/google/callback`.

```bash
# 1. auth settings and signing keys
cd services/auth-service
cp .env.example .env            # set GOOGLE_CLIENT_ID and GOOGLE_CLIENT_SECRET
mkdir -p keys
openssl genpkey -algorithm RSA -pkeyopt rsa_keygen_bits:2048 -out keys/private.pem
openssl rsa -in keys/private.pem -pubout -out keys/public.pem
chmod 644 keys/*.pem
cd ../..

# 2. point the face service at event-service's LocalStack
export SQS_ENDPOINT_URL=http://event-service-localstack:4566
export SQS_JOB_QUEUE_URL=$SQS_ENDPOINT_URL/000000000000/job-queue
export SQS_RESULTS_QUEUE_URL=$SQS_ENDPOINT_URL/000000000000/results-queue
export B2_ENDPOINT_URL=$SQS_ENDPOINT_URL

# 3. start each stack under one project name (do not merge the files with several -f flags)
dc() { docker compose -p smartdrive "$@"; }
dc -f services/auth-service/docker-compose.yml up -d --build auth-service
dc -f services/event-service/docker-compose.yml up -d --build event-service
dc -f frontend/docker-compose.yml up -d --build
dc -f docker-compose.yml up -d caddy
dc -f services/face-recognition/docker-compose.test.yml up -d --wait face-recognition-postgres
dc -f services/face-recognition/docker-compose.yml build api     # compiles dlib, takes a while
dc -f services/face-recognition/docker-compose.yml run --rm api alembic upgrade head
dc -f services/face-recognition/docker-compose.yml up -d
```

Open <https://localhost> (Caddy uses its own local certificate authority).

- **Face worker concurrency.** If the worker exits with code 139, put `WORKER_CONCURRENCY=1` and
  `SQS_MAX_MESSAGES=1` in `services/face-recognition/.env` and start it again.
- The face database lives in memory. After restarting its container, run the migration again.

### Make yourself an admin

Sign in once, then:

```bash
docker compose -p smartdrive -f services/auth-service/docker-compose.yml exec postgres \
  psql -U smartdrive -d smartdrive -c "UPDATE users SET role='admin' WHERE email='you@example.com';"
```

Sign in again and open `/admin` to create events and upload photos.

## Tests

```bash
(cd services/auth-service   && go test ./... -race -count=1)
(cd services/event-service  && go test ./... -race -count=1 -p 1)
(cd services/face-recognition && uv run pytest tests/ -m unit)
(cd frontend && bun test)
```

Integration tests need their databases and queues; see each service's README.

## Deploy to AWS

Terraform creates an Application Load Balancer, two auto scaling groups (web and face
recognition), RDS PostgreSQL, ElastiCache Valkey and SQS queues. GitHub Actions publishes the
images to GHCR. The full steps, costs and limits are in [infra/README.md](infra/README.md).

```bash
cd infra/terraform
terraform init
terraform apply -target=aws_route53_zone.main    # then delegate the subdomain with NS records
terraform plan -out tfplan && terraform apply tfplan
terraform destroy                                # tear everything down
```

## Contributing

See [CONTRIBUTING.MD](CONTRIBUTING.MD).
