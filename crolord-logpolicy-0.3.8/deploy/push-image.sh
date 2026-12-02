#!/usr/bin/env bash
set -euo pipefail

if [[ $# != 1 || ! $1 =~ ^[a-z0-9][a-z0-9.:-]*/[a-z0-9][a-z0-9./_-]*$ ]]; then
  printf '用法: bash deploy/push-image.sh <ACR域名/命名空间/仓库>\n' >&2
  exit 2
fi
cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.."
image_repo=$1
image_tag="${image_repo}:crolord-logpolicy-0.3.8"
builder="${CROLORD_BUILDX_BUILDER:-ack-sls-online-buildx}"

sha256sum -c dist/SHA256SUMS >&2
if ! docker buildx inspect "$builder" >/dev/null; then
  docker buildx create --name "$builder" --driver docker-container >&2
fi
docker buildx build --builder "$builder" -f Dockerfile.release \
  --platform linux/amd64,linux/arm64 --tag "$image_tag" --push . >&2
manifest=$(docker buildx imagetools inspect "$image_tag")
digest=$(awk '$1 == "Digest:" {print $2; exit}' <<< "$manifest")
[[ $digest =~ ^sha256:[a-f0-9]{64}$ ]] || { printf '无法读取 ACR 镜像 digest\n' >&2; exit 1; }
printf '%s@%s\n' "$image_repo" "$digest"
