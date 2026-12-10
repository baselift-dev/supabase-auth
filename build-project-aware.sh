#!/usr/bin/env bash
# Build + push the project-aware GoTrue fork image to ECR.
set -euo pipefail

cd "$(dirname "$0")"

REG="${REG:-288761729453.dkr.ecr.us-east-2.amazonaws.com}"
REPO="${REPO:-supabase/gotrue}"
AUTH_SHA="$(git rev-parse --short=8 HEAD)"
TAG="${TAG:-v2.158.1-multiproject-${AUTH_SHA}-arm64}"
PLATFORM="${PLATFORM:-linux/arm64}"
RUN_TESTS="${RUN_TESTS:-1}"
PUSH_LATEST="${PUSH_LATEST:-0}"

REGION_FROM_REG=""
if [[ "$REG" =~ \.dkr\.ecr\.([a-z0-9-]+)\.amazonaws\.com$ ]]; then
  REGION_FROM_REG="${BASH_REMATCH[1]}"
fi
REGION="${AWS_REGION_OVERRIDE:-${REGION_FROM_REG:-${AWS_REGION:-us-east-2}}}"

if [[ -n "${DOCKER:-}" ]]; then
  DOCKER_CMD=( $DOCKER )
else
  DOCKER_CMD=(docker)
fi

if [[ "$RUN_TESTS" == "1" ]]; then
  go test ./internal/api ./internal/conf
fi

aws ecr get-login-password --region "$REGION" \
  | "${DOCKER_CMD[@]}" login --username AWS --password-stdin "$REG" >/dev/null

aws ecr describe-repositories --repository-names "$REPO" --region "$REGION" >/dev/null 2>&1 \
  || aws ecr create-repository --repository-name "$REPO" --region "$REGION" >/dev/null

build_args=(--platform "$PLATFORM" -t "$REG/$REPO:$TAG")
if [[ "$PUSH_LATEST" == "1" ]]; then
  build_args+=(-t "$REG/$REPO:project-aware-latest")
fi
"${DOCKER_CMD[@]}" build "${build_args[@]}" .

"${DOCKER_CMD[@]}" push "$REG/$REPO:$TAG"
if [[ "$PUSH_LATEST" == "1" ]]; then
  "${DOCKER_CMD[@]}" push "$REG/$REPO:project-aware-latest"
fi

echo "pushed $REG/$REPO:$TAG"
