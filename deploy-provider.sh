#!/usr/bin/env bash
set -euo pipefail
revision=${1:?pass the commit SHA}
[[ $revision =~ ^[0-9a-f]{40}$ ]] || { echo 'invalid revision' >&2; exit 2; }
env_file=${DRAMAHAVEN_ENV_FILE:?Set DRAMAHAVEN_ENV_FILE}
compose_file=${DRAMAHAVEN_COMPOSE_FILE:?Set DRAMAHAVEN_COMPOSE_FILE}
compose=(docker compose --env-file "$env_file" -f "$compose_file" --profile isolated-shorten)
tag_var=SHORTEN_IMAGE_TAG
service_name=shorten
container_name=dramahaven-shorten-1
if grep -Eiq '^SHORTEN_ENABLED=false$' "$env_file"; then echo "shorten paused; skipped deployment."; exit 0; fi
old_image=$(docker inspect --format '{{.Image}}' "$container_name" 2>/dev/null || true)
if [[ -n $old_image ]]; then docker tag "$old_image" dramahaven-shorten:rollback; fi
docker build --pull --label "org.opencontainers.image.revision=$revision" -t "dramahaven-shorten:$revision" .
rollback() {
  if [[ -z $old_image ]]; then
    "${compose[@]}" stop "$service_name" || true
    return
  fi
  docker tag "$old_image" dramahaven-shorten:rollback
  env "$tag_var=rollback" "${compose[@]}" up -d --no-deps --pull never --wait --wait-timeout 180 "$service_name" || true
}
if ! env "$tag_var=$revision" "${compose[@]}" up -d --no-deps --pull never --wait --wait-timeout 180 "$service_name"; then
  rollback
  exit 1
fi
if ! "${compose[@]}" exec -T frontend node -e '
  fetch("http://shorten:8096/v1/dramas?limit=1", {headers:{"X-Connector-Token":process.env.CONNECTOR_TOKEN}})
    .then(r=>{if(!r.ok) throw Error(`catalogue HTTP ${r.status}`); return r.json()})
    .then(j=>{if(j.provider!=="shorten" || !Number.isInteger(j.indexedTotal)) throw Error("invalid catalogue")})
    .catch(e=>{console.error(e.message);process.exit(1)})
'; then
  rollback
  exit 1
fi
echo "shorten deployed at revision $revision"
