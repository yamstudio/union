#!/usr/bin/env bash
# Test driver for the converge container test: calls the deploy API of the e2ed harness with a test token (a file in /tmp/tok).
#   e2e-api.sh call <token|none> <METHOD> <path> [json]   print "<http code> <body>"
#   e2e-api.sh deploy <token> <json>                      POST a deployment, wait for it to end, print "<state> <id>"
#   e2e-api.sh rollback <token> <id>                      POST a rollback of <id>'s namespace, wait, print "<state> <id>"
set -euo pipefail
# Through the real edge: the per-zone client certificate and the public host name, as the CDN would.
api=https://deploy.example.com
curl_edge=(--cacert /tmp/pki/oca.pem --resolve deploy.example.com:443:127.0.0.1 --cert /tmp/pki/client.pem --key /tmp/pki/client.key)

call() { # call <token|none> <METHOD> <path> [json]
  local tok=$1 method=$2 path=$3 body=${4:-} code
  local args=("${curl_edge[@]}" -sS --max-time 20 -o /tmp/api.body -w '%{http_code}' -X "$method")
  if [[ $tok != none ]]; then args+=(-H "Authorization: Bearer $(cat "/var/lib/e2e/tok/$tok")"); fi
  if [[ -n $body ]]; then args+=(-H 'Content-Type: application/json' -d "$body"); fi
  code=$(curl "${args[@]}" "$api$path" || true)
  printf '%s %s\n' "$code" "$(cat /tmp/api.body)"
}

field() { sed -n "s/.*\"$1\":\"\\([^\"]*\\)\".*/\\1/p"; }

wait_for() { # wait_for <token> <id>
  local out state i
  for ((i = 0; i < 300; i++)); do
    out=$(call "$1" GET "/v1/deployments/$2")
    state=$(field state <<<"$out")
    case $state in healthy | failed | rolled-back) printf '%s %s\n' "$state" "$2"; return 0 ;; esac
    sleep 1
  done
  printf 'timeout %s\n' "$2"
  return 1
}

start() { # start <token> <METHOD> <path> [json]: expect 202 and wait
  local out id
  out=$(call "$@")
  [[ $out == 202\ * ]] || { printf 'refused %s\n' "${out%% *}"; return 1; }
  id=$(field id <<<"$out")
  wait_for "$1" "$id"
}

case ${1:-} in
  call) shift; call "$@" ;;
  deploy) start "$2" POST /v1/deployments "$3" ;;
  rollback) start "$2" POST "/v1/deployments/$3/rollback" ;;
  *) echo "usage: e2e-api.sh call|deploy|rollback ..." >&2; exit 2 ;;
esac
