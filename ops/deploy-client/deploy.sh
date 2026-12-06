#!/usr/bin/env bash
# Deploys one image archive to the union platform from a GitHub Actions job, using only the job's OIDC identity: no secret exists.
# The job must run in the environment the app's deploy identity trusts and have `id-token: write`. Needs bash, curl, jq, sha256sum.
#
#   deploy.sh [-h] deploy   ARCHIVE      upload ARCHIVE, start a deployment, wait for it, check that the platform runs that archive
#   deploy.sh [-h] rollback              swap the running and the previous version, wait, report
#   deploy.sh [-h] status                print which versions run (by archive hash)
#
# Configuration (environment):
#   UNION_TENANT_ID, UNION_CLIENT_ID  the Entra tenant and the app's deploy identity (application id)
#   UNION_API_AUDIENCE                the deploy API's audience, e.g. api://<api name>
#   UNION_DEPLOY_URL                  https://union.<domain>
#   UNION_IMAGES_URL                  https URL of the images container (the platform's images_url output; needed by `deploy`)
#   UNION_TAG                         the tag part of the blob name (default: the commit)
#   UNION_ENV                         JSON object of environment variables for the app (default {})
#   UNION_SHOW_LOG                    failure (default), always or never: print the job log (app and migration output) into this job's log
#   UNION_WAIT_SECONDS                how long to wait for the deployment (default 900)
set -euo pipefail

die() { echo "::error::$*" >&2; exit 1; }
need() { [[ -n ${!1:-} ]] || die "$1 is not set"; }

# b64url_json <jwt> <part>: the decoded JSON of a JWT's payload (part 2).
jwt_payload() {
  local p
  p=$(cut -d. -f2 <<<"$1" | tr '_-' '/+')
  while (( ${#p} % 4 )); do p+='='; done
  base64 -d <<<"$p"
}

# blob_name <oid> <tag> <sha256>: the one name shape the platform accepts, under the caller's own prefix.
blob_name() {
  local tag
  tag=$(printf '%s' "$2" | tr -c 'A-Za-z0-9._-' '-' | cut -c1-100)
  [[ $tag =~ ^[A-Za-z0-9] ]] || tag="v$tag"
  printf '%s/%s-%s.tar.gz' "$1" "$tag" "$3"
}

# entra_token <scope>: GitHub's OIDC token exchanged for an Entra access token for <scope> (client credentials, federated assertion).
entra_token() {
  local assertion resp
  need ACTIONS_ID_TOKEN_REQUEST_URL; need ACTIONS_ID_TOKEN_REQUEST_TOKEN; need UNION_TENANT_ID; need UNION_CLIENT_ID
  assertion=$(curl -sSf -H "Authorization: Bearer $ACTIONS_ID_TOKEN_REQUEST_TOKEN" "$ACTIONS_ID_TOKEN_REQUEST_URL&audience=api://AzureADTokenExchange" | jq -r .value)
  [[ -n $assertion && $assertion != null ]] || die "could not get the job's OIDC token (does the job have id-token: write?)"
  resp=$(curl -sS "https://login.microsoftonline.com/$UNION_TENANT_ID/oauth2/v2.0/token" \
    --data-urlencode "client_id=$UNION_CLIENT_ID" --data-urlencode "grant_type=client_credentials" \
    --data-urlencode "scope=$1" --data-urlencode "client_assertion_type=urn:ietf:params:oauth:client-assertion-type:jwt-bearer" \
    --data-urlencode "client_assertion=$assertion")
  jq -er .access_token <<<"$resp" || die "token exchange refused: $(jq -r '.error_description // .error // "no detail"' <<<"$resp" | head -c 300)"
}

# api <token> <METHOD> <path> [json]: prints "<http code>" on the first line and the body after it.
api() {
  local tok=$1 method=$2 path=$3 body=${4:-} args code
  args=(-sS --max-time 60 -o "$work/body" -w '%{http_code}' -X "$method" -H "Authorization: Bearer $tok")
  if [[ -n $body ]]; then args+=(-H 'Content-Type: application/json' -d "$body"); fi
  code=$(curl "${args[@]}" "${UNION_DEPLOY_URL%/}$path") || code=000
  printf '%s\n' "$code"
  cat "$work/body" 2>/dev/null || true
}

# wait_job <token> <id>: poll to a terminal state; print the owner-visible job log; succeed only on "healthy".
wait_job() {
  local tok=$1 id=$2 out code state reason deadline
  deadline=$(( $(date +%s) + ${UNION_WAIT_SECONDS:-900} ))
  while :; do
    out=$(api "$tok" GET "/v1/deployments/$id")
    code=${out%%$'\n'*}
    [[ $code == 200 ]] || die "polling the deployment failed (HTTP $code)"
    state=$(jq -r .state <<<"${out#*$'\n'}")
    reason=$(jq -r '.reason // ""' <<<"${out#*$'\n'}")
    case $state in
      healthy | failed | rolled-back) break ;;
    esac
    (( $(date +%s) < deadline )) || die "timed out waiting for the deployment (last state: $state)"
    sleep 3
  done
  out=$(api "$tok" GET "/v1/deployments/$id/log")
  show=${UNION_SHOW_LOG:-failure}
  if [[ $show == always || ( $show == failure && $state != healthy ) ]] && [[ ${out%%$'\n'*} == 200 && -n ${out#*$'\n'} ]]; then
    echo "::group::output of the migration and the start"
    printf '%s\n' "${out#*$'\n'}"
    echo "::endgroup::"
  fi
  echo "deployment $id: $state${reason:+ ($reason)}"
  [[ $state == healthy ]]
}

get_status() { # get_status <token>: prints the status JSON
  local out
  out=$(api "$1" GET /v1/status)
  [[ ${out%%$'\n'*} == 200 ]] || die "status failed (HTTP ${out%%$'\n'*})"
  printf '%s\n' "${out#*$'\n'}"
}

cmd_deploy() {
  local archive=$1 sha oid name stok atok url body out code id st
  [[ -f $archive ]] || die "no such file: $archive"
  need UNION_API_AUDIENCE; need UNION_DEPLOY_URL; need UNION_IMAGES_URL
  sha=$(sha256sum "$archive" | cut -d' ' -f1)
  atok=$(entra_token "$UNION_API_AUDIENCE/.default"); echo "::add-mask::$atok"
  oid=$(jwt_payload "$atok" | jq -er .oid) || die "the API token carries no oid"
  echo "::add-mask::$oid" # an identifier of the tenant: it must not show in a public repository's log
  name=$(blob_name "$oid" "${UNION_TAG:-${GITHUB_SHA:-manual}}" "$sha")
  stok=$(entra_token "https://storage.azure.com/.default"); echo "::add-mask::$stok"
  url="${UNION_IMAGES_URL%/}/$name"
  # One Put Blob and nothing else: the identity may write under its own prefix and cannot read or list, so no existence check.
  code=$(curl -sS --max-time 1800 -o "$work/put" -w '%{http_code}' -X PUT -H "Authorization: Bearer $stok" -H 'x-ms-version: 2023-11-03' \
    -H 'x-ms-blob-type: BlockBlob' -H 'Content-Type: application/gzip' --data-binary "@$archive" "$url") || code=000
  [[ $code == 201 ]] || die "upload refused (HTTP $code)"
  echo "uploaded archive $sha"
  body=$(jq -cn --arg blob "$name" --arg sha "$sha" --argjson env "${UNION_ENV:-{\}}" '{blob:$blob, sha256:$sha, env:$env}')
  out=$(api "$atok" POST /v1/deployments "$body")
  code=${out%%$'\n'*}
  [[ $code == 202 ]] || die "the deployment was refused (HTTP $code; 400 is a request or descriptor the platform does not accept, 409 a deployment already running)"
  id=$(jq -r .id <<<"${out#*$'\n'}")
  wait_job "$atok" "$id" || die "the deployment did not become healthy"
  st=$(get_status "$atok")
  # The proof the pipeline wants: what runs is the archive built here.
  [[ $(jq -r .current.sha256 <<<"$st") == "$sha" ]] || die "the platform runs a different archive than the one deployed"
  echo "running archive $sha"
  [[ -z ${GITHUB_OUTPUT:-} ]] || printf 'sha256=%s\njob=%s\n' "$sha" "$id" >>"$GITHUB_OUTPUT"
}

cmd_rollback() {
  local atok out id
  need UNION_API_AUDIENCE; need UNION_DEPLOY_URL
  atok=$(entra_token "$UNION_API_AUDIENCE/.default"); echo "::add-mask::$atok"
  out=$(api "$atok" POST /v1/rollback)
  [[ ${out%%$'\n'*} == 202 ]] || die "the rollback was refused (HTTP ${out%%$'\n'*})"
  id=$(jq -r .id <<<"${out#*$'\n'}")
  wait_job "$atok" "$id" || die "the rollback did not become healthy"
  get_status "$atok"
}

cmd_status() {
  local atok
  need UNION_API_AUDIENCE; need UNION_DEPLOY_URL
  atok=$(entra_token "$UNION_API_AUDIENCE/.default"); echo "::add-mask::$atok"
  get_status "$atok"
}

main() {
  case ${1:-} in
    -h | --help | '') sed -n '2,/^set -euo/p' "${BASH_SOURCE[0]}" | sed '$d;s/^# \{0,1\}//'; [[ ${1:-} ]] || exit 2; exit 0 ;;
  esac
  work=$(mktemp -d); trap 'rm -rf "$work"' EXIT
  case $1 in
    deploy) [[ $# == 2 ]] || die "usage: deploy ARCHIVE"; cmd_deploy "$2" ;;
    rollback) cmd_rollback ;;
    status) cmd_status ;;
    *) die "unknown command: $1" ;;
  esac
}

if [[ ${BASH_SOURCE[0]} == "$0" ]]; then main "$@"; fi
