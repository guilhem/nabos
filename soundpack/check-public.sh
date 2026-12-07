#!/usr/bin/env bash
# Use the same anonymous GHCR pull scope as devices; never consult a Docker login.
set -euo pipefail
lock=soundpack/lock.json
repo=$(jq -er .repository "$lock")
[[ "$repo" == ghcr.io/guilhem/nabos-sounds ]]
digest=$(jq -er .manifestDigest "$lock")
name=${repo#ghcr.io/}
token=$(curl -fsS --retry 3 --get https://ghcr.io/token --data-urlencode service=ghcr.io --data-urlencode "scope=repository:$name:pull" | jq -er .token)
actual=$(curl -fsS --retry 3 -H "Authorization: Bearer $token" -H 'Accept: application/vnd.oci.image.manifest.v1+json' "https://ghcr.io/v2/$name/manifests/$digest" | sha256sum)
[[ "sha256:${actual%% *}" == "$digest" ]]
curl -fsSI --retry 3 -H "Authorization: Bearer $token" "https://ghcr.io/v2/$name/blobs/$(jq -er .layerDigest "$lock")" >/dev/null
