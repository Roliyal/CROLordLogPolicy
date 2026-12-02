#!/usr/bin/env bash
set -euo pipefail
umask 022

cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.."
root=$PWD

command -v helm >/dev/null || { echo '构建需要 Helm 3.17 或更新版本' >&2; exit 1; }
go_min=$(awk '$1 == "go" {print $2; exit}' go.mod)
stage=$(mktemp -d "$root/.build-release.XXXXXXXX")
trap 'rm -rf -- "$stage"' EXIT
mkdir -p "$stage"/{dist/linux-amd64,dist/linux-arm64,helm}

build_go() {
  local output=$1
  export CGO_ENABLED=0 GOFLAGS=-mod=readonly GOTOOLCHAIN=local GOWORK=off
  go test ./...
  GOOS=linux GOARCH=amd64 go build -trimpath -buildvcs=false -ldflags='-s -w' \
    -o "$output/dist/linux-amd64/controller" ./cmd/controller
  GOOS=linux GOARCH=arm64 go build -trimpath -buildvcs=false -ldflags='-s -w' \
    -o "$output/dist/linux-arm64/controller" ./cmd/controller
}

go_local=$(GOTOOLCHAIN=local go env GOVERSION 2>/dev/null || true)
if [[ $go_local =~ ^go[0-9]+\.[0-9]+(\.[0-9]+)?$ ]] &&
   [[ $(printf '%s\n' "$go_min" "${go_local#go}" | sort -V | head -1) == "$go_min" ]]; then
  build_go "$stage"
else
  command -v docker >/dev/null || { printf '构建需要 Go %s 或可运行官方 Go 镜像的 Docker\n' "$go_min" >&2; exit 1; }
  docker run --rm --user "$(id -u):$(id -g)" --cap-drop ALL \
    --security-opt no-new-privileges \
    --mount "type=bind,source=$root,target=/src,readonly" \
    --mount "type=bind,source=$stage,target=/output" \
    --env GOPATH=/tmp/go --env GOCACHE=/tmp/go-build --workdir /src \
    "docker.io/library/golang:$go_min" bash -euo pipefail -c "$(declare -f build_go); build_go /output"
fi

test_image="registry.example.com/sls/controller@sha256:$(printf '%064d' 0)"
helm lint charts/crolord-logpolicy --set-string "controllerImage=$test_image" \
  --set-string defaults.project=test-project --set-string defaults.logstore=test-logstore
helm lint charts/attach --set-string workload=demo
helm template demo charts/attach --set-string workload=demo \
  --set-string 'sharedNodes={worker-a,worker-b}' > "$stage/shared-render.yaml"
grep -Fq '  sharedNodes:' "$stage/shared-render.yaml"
grep -Fq '    - "worker-a"' "$stage/shared-render.yaml"
grep -Fq '    - "worker-b"' "$stage/shared-render.yaml"
helm template legacy charts/attach --set-string workload=demo \
  --set-string sharedNode=worker-a > "$stage/legacy-render.yaml"
grep -Fq 'logging.crolord.roliyal.com/shared-node: "worker-a"' "$stage/legacy-render.yaml"
cmp deploy/crd.yaml charts/crolord-logpolicy/crds/logpolicies.yaml
helm package charts/crolord-logpolicy charts/attach --destination "$stage/helm"

(
  cd -- "$stage"
  sha256sum dist/linux-amd64/controller dist/linux-arm64/controller > dist/SHA256SUMS
)
mkdir -p dist/linux-amd64 dist/linux-arm64 helm
mv -f -- "$stage"/dist/linux-amd64/controller dist/linux-amd64/controller
mv -f -- "$stage"/dist/linux-arm64/controller dist/linux-arm64/controller
mv -f -- "$stage"/dist/SHA256SUMS dist/SHA256SUMS
mv -f -- "$stage"/helm/*.tgz helm/
printf '\n0.3.8 构建完成。Controller 在 dist/，Chart 在 helm/。\n'
