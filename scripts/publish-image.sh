#!/usr/bin/env bash
# Push image-<name>-{amd64,arm64}.tar[.gz] from the working directory to
# ghcr.io/nsc99/<name> as sha-<commit>-<arch>, then the multi-arch manifest as
# sha-<commit>, plus latest when the push is master's current head.
# Runs in GitHub Actions after `docker login ghcr.io`.
set -euo pipefail
name=${1:?image name required}
image=ghcr.io/nsc99/$name
revision=$(git rev-parse HEAD)
for arch in amd64 arm64; do
  archive=$(compgen -G "image-$name-$arch.tar*")
  loaded=$(docker load --input "$archive" | sed -n 's/^Loaded image: //p')
  [ -n "$loaded" ] || { echo "no tagged image in $archive" >&2; exit 1; }
  docker tag "$loaded" "$image:sha-$revision-$arch"
  docker push "$image:sha-$revision-$arch"
done
tags=("sha-$revision")
if [ "$GITHUB_EVENT_NAME" = push ]; then
  master_revision=$(git ls-remote origin refs/heads/master | cut -f1)
  if [ "$revision" = "$master_revision" ]; then tags+=(latest); fi
fi
for tag in "${tags[@]}"; do
  docker manifest create "$image:$tag" \
    "$image:sha-$revision-amd64" "$image:sha-$revision-arm64"
  docker manifest push "$image:$tag"
done
