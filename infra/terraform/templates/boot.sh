#!/bin/bash
# First boot of a SmartDrive instance, either tier. cloud-init runs this once, as
# root, after writing /opt/smartdrive/{docker-compose.prod.yml,Caddyfile,.env,boot.env}.
# Containers come back on a reboot through their restart policy, not through this.
set -euo pipefail
cd /opt/smartdrive
# shellcheck source=/dev/null
. ./boot.env # TIER, AWS_REGION, SSM_PREFIX, COMPOSE_VERSION, FACE_GPU

# Docker ships on the GPU AMI (face_gpu) with the NVIDIA runtime already wired; Amazon Linux
# 2023 (app tier, and the face tier on CPU) needs it installed. Neither ships the compose plugin for sure.
if ! command -v docker >/dev/null; then
	command -v dnf >/dev/null || {
		echo "boot: no docker on this AMI, and no dnf to install it" >&2
		exit 1
	}
	dnf install -y docker
fi
command -v aws >/dev/null || {
	echo "boot: no aws cli on this AMI; it reads its secrets from SSM" >&2
	exit 1
}
systemctl enable --now docker
if ! docker compose version >/dev/null 2>&1; then
	mkdir -p /usr/local/lib/docker/cli-plugins
	curl -fsSL -o /usr/local/lib/docker/cli-plugins/docker-compose \
		"https://github.com/docker/compose/releases/download/${COMPOSE_VERSION}/docker-compose-linux-x86_64"
	chmod +x /usr/local/lib/docker/cli-plugins/docker-compose
fi

param() {
	aws ssm get-parameter --region "$AWS_REGION" --with-decryption \
		--name "$SSM_PREFIX/$1" --query Parameter.Value --output text
}

umask 077
param "$TIER/env" >"$TIER.env"
if [ "$TIER" = app ]; then
	mkdir -p keys
	param app/jwt_private_key >keys/private.pem
	param app/jwt_public_key >keys/public.pem
	# auth-service runs as distroless `nonroot` (65532) and reads them read-only.
	chown -R 65532:65532 keys
	chmod 0500 keys
fi

param shared/ghcr_token | docker login ghcr.io -u "$(param shared/ghcr_user)" --password-stdin

# The NVIDIA device reservation fails on a host without the runtime, so it is an override.
files=(-f docker-compose.prod.yml)
[ "$FACE_GPU" = true ] && files+=(-f docker-compose.gpu.yml)
compose() { docker compose "${files[@]}" --profile "$TIER" "$@"; }
compose pull
if [ "$TIER" = face ]; then
	# shortcut: unguarded (alembic takes no lock). Safe while face instances boot one
	# at a time: min 1, and instance refresh launches the new one before stopping
	# the old. Wrap it in pg_advisory_lock if several can boot at once on a new
	# migration.
	compose run --rm --no-deps api alembic upgrade head
fi
compose up -d
