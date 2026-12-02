#!/usr/bin/env bash
set -euo pipefail

if [[ $# != 1 || ! $1 =~ ^[a-z0-9][a-z0-9.:/-]+/[a-z0-9][a-z0-9._/-]+$ ]]; then
  printf '用法：%s ACR_HOST/命名空间/仓库\n' "$0" >&2
  exit 2
fi

root=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)
repo=$1
builder=${CROLORD_BUILDX_BUILDER:-ack-sls-online-buildx}
tag=crolord-oom-probe-0.3.7
cd -- "$root"
sha256sum -c dist/SHA256SUMS >&2
docker buildx inspect "$builder" >/dev/null 2>&1 ||
  docker buildx create --name "$builder" --driver docker-container >&2
docker buildx build --builder "$builder" --platform linux/amd64,linux/arm64 \
  -t "$repo:$tag" --push . >&2
manifest=$(docker buildx imagetools inspect "$repo:$tag")
digest=$(awk '$1 == "Digest:" {print $2; exit}' <<< "$manifest")
[[ $digest =~ ^sha256:[a-f0-9]{64}$ ]]
printf '%s@%s\n' "$repo" "$digest"
