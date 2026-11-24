# Deploying SmartDrive to AWS

```
Cloudflare (codingwithsaksham.me) -NS-> Route 53 (smartdrive.…) -> ALB :443, ACM cert (:80 redirects)
  /api/faces/*  -> gpu group: g4dn.xlarge, Caddy :80 -> face api + face worker
  everything    -> app group: t3.small,    Caddy :80 -> frontend, auth-service, event-service
RDS Postgres 17 + ElastiCache Valkey (private subnets) · SQS job/results queues + DLQs
Images: GitHub Actions -> GHCR · boot config and secrets: user-data + SSM Parameter Store
```

Everything lives in `infra/terraform` (one flat module). An instance holds no
state of its own: Postgres and Redis are shared, so either group can scale out
or be replaced, and a change to the launch template rolls the group,
starting each new instance before the old one stops.

Rough cost on demand, us-east-1: ~$384/mo for the always-on GPU instance, plus ~$75
for the ALB, app instance, RDS, ElastiCache and public IPv4s. There is no NAT gateway.

## First deploy

1. **Ask for GPU quota first.** Approval can take days. In the Service Quotas
   console (EC2), raise *Running On-Demand G and VT instances*
   (`L-DB2E81BA`) to at least 4 vCPUs, one g4dn.xlarge.
2. **Delegate the site's subdomain to Route 53.** The parent domain stays on
   Cloudflare. Create the zone on its own first, so its nameservers are known before
   the certificate waits on DNS validation:
   ```sh
   cd infra/terraform && terraform init
   terraform apply -target=aws_route53_zone.main
   terraform output name_servers
   ```
   In Cloudflare (codingwithsaksham.me → DNS), add one `NS` record per nameserver,
   all with the name `smartdrive` (NS records are never proxied). Go on once
   `dig +short NS smartdrive.codingwithsaksham.me` lists the same four.
3. **Get the images built.** Merge to `main`, and `Images` (`.github/workflows/images.yml`)
   pushes `ghcr.io/deus0301/sat-drive-*:{<sha>,latest}`. Then create a GitHub PAT
   with `read:packages` for the instances, and prove it can pull before anything
   boots with it. The packages belong to `deus0301`, so a PAT from another account
   needs access to them, or every instance fails at `compose pull` and the groups
   keep replacing it:
   ```sh
   echo "$PAT" | docker login ghcr.io -u <pat owner> --password-stdin
   docker pull ghcr.io/deus0301/sat-drive-auth-service:latest
   ```
4. **Set up AWS credentials** (`aws configure`, or SSO) for an admin of the target account.
5. **Fill in `infra/terraform/terraform.tfvars`** from `terraform.tfvars.example`.
   It is gitignored, and so is the state: both hold every production secret.
6. **Run Terraform:**
   ```sh
   cd infra/terraform
   terraform plan -out tfplan
   terraform apply tfplan
   ```
   Terraform generates the RSA keypair auth-service signs tokens with, and the
   database password. It renders each tier's env file, and stores all of them
   in SSM under `/smartdrive/`.
7. **Google OAuth:** add `https://<domain>/api/auth/v1/oauth/google/callback` to
   the OAuth client's authorized redirect URIs.
8. **B2 CORS:** browsers upload straight to B2, so add the site's origin:
   ```sh
   B2_KEY_ID=… B2_KEY=… B2_BUCKET_ID=… infra/b2-cors.sh https://<domain>           # shows the change
   B2_KEY_ID=… B2_KEY=… B2_BUCKET_ID=… infra/b2-cors.sh https://<domain> --apply
   ```
9. **Check it:**
   ```sh
   caddy/routes_test.sh https://<domain>
   curl -fsS https://<domain>/api/events/health
   curl -fsS https://<domain>/api/faces/ready
   ```
10. **Seed the first admin.** Sign in once, then run this from an app instance
    (Session Manager, `cd /opt/smartdrive`):
    ```sh
    docker run --rm -it --env-file app.env postgres:17-alpine sh -c 'psql "$DATABASE_URL"'
    -- then, at the psql prompt:
    UPDATE users SET role = 'admin' WHERE email = '<you>';
    ```
    It takes effect within one access-token lifetime (15 minutes).

## Day to day

- **Deploy a build:** `terraform apply -var image_tag=<commit sha>`. The changed
  launch template rolls both groups. Using `latest` deploys whatever `main` last built,
  but only on instances that boot after it. To force that without a template change,
  run `aws autoscaling start-instance-refresh --auto-scaling-group-name smartdrive-<app|gpu>`.
- **Shell on an instance:** use Session Manager (`aws ssm start-session --target <id>`).
  There is no SSH and port 22 is closed. Everything is in `/opt/smartdrive`, and
  `docker compose -f docker-compose.prod.yml --profile <tier> logs -f` shows the logs.
- **Scaling:**
  - The app group tracks 60% CPU.
  - The GPU group tracks job-queue backlog per instance (`gpu_backlog_per_instance`,
    50 by default). That's AWS's SQS pattern, done as metric math.
  - The GPU group keeps one instance, because face registration is answered by the
    GPU tier.
- **A face migration** runs from the GPU tier's boot script (`alembic upgrade head`)
  before the containers start.
  - auth-service applies its schema itself (AutoMigrate), and so does event-service
    (goose, under an advisory lock).

## Known limits

- **`MATCH_MAX_DISTANCE` is uncalibrated.** It defaults to the repository's
  placeholder, 0.078, which was chosen against HOG. Production runs the CNN detector,
  so set it from evaluation data. Switching detectors (`FACE_DETECTION_MODEL`) later
  means every user registers their face again, so settle it before launch.
  `RETROACTIVE_MAX_DISTANCE` (`retroactive_max_distance`) has the same placeholder and
  needs its own calibration: it compares a new registration against every stored face.
- **Concurrency is one job per GPU instance** (`WORKER_CONCURRENCY=1`), because
  concurrent dlib CUDA calls from one process are unverified. Raise it after a load
  test on the instance.
- **State is local** (`terraform.tfstate`). Move it to an S3 backend before a
  second person runs Terraform.
- **The face migration is unguarded.** It is safe while GPU instances boot one at a
  time, but not if several boot together onto a new migration.
- **A new AMI rolls the groups.** The AMIs come from AWS's "latest" SSM parameters,
  so an apply after AWS publishes a new one also rolls the groups.
- **Kubernetes (EKS) is not set up yet.** The images, env files and health checks
  carry over as they are.
