#!/usr/bin/env zsh
# Tests for ops/deploy-client/deploy.sh with a stand-in curl: the blob name, the token handling, the order of calls, and the checks that
# a deployment is healthy and that the platform runs the archive that was built. No network. All values are invented.
emulate -L zsh
setopt err_exit no_unset pipe_fail

typeset -g script=${0:A:h:h}/ops/deploy-client/deploy.sh
typeset -gi failures=0 total=0
typeset -g tmp
tmp=$(mktemp -d)
trap 'rm -rf -- $tmp' EXIT
mkdir -p $tmp/bin

oid=12345678-1234-1234-1234-1234567890ab
b64() { print -rn -- "$1" | base64 | tr -d '=\n' | tr '+/' '-_' }
jwt="$(b64 '{"alg":"RS256"}').$(b64 "{\"oid\":\"$oid\",\"roles\":[\"deploy\"]}").sig"

# The stand-in curl answers by URL and records "METHOD URL" lines. Behaviour is switched by files in $tmp (final state, uploaded sha).
cat > $tmp/bin/curl <<FAKE
#!/usr/bin/env bash
out=""; w=""; method=GET; url=""; body=""
args=("\$@")
for ((i = 0; i < \${#args[@]}; i++)); do
  case \${args[i]} in
    -o) out=\${args[++i]} ;;
    -w) w=\${args[++i]} ;;
    -X) method=\${args[++i]} ;;
    -d) body=\${args[++i]} ;;
    --data-urlencode|-H|--max-time) i=\$((i+1)) ;;
    --data-binary) i=\$((i+1)) ;;
    -*) ;;
    *) url=\${args[i]} ;;
  esac
done
echo "\$method \$url \$body" >> $tmp/calls
reply() { # reply <code> <body>
  if [[ -n \$out ]]; then printf '%s' "\$2" > "\$out"; else printf '%s' "\$2"; fi
  if [[ -n \$w ]]; then printf '%s' "\$1"; fi
  exit 0
}
case \$url in
  *ACTIONS*) reply 200 '{"value":"gh-oidc"}' ;;
  *login.microsoftonline.com*) reply 200 '{"access_token":"$jwt"}' ;;
  *store.example.com*) reply \$(cat $tmp/put-code 2>/dev/null || echo 201) '' ;;
  */v1/deployments/*/log) reply 200 "migrate: ok" ;;
  */v1/deployments/*) reply 200 "{\"id\":\"j1\",\"state\":\"\$(cat $tmp/state)\"}" ;;
  */v1/deployments) reply \$(cat $tmp/create-code 2>/dev/null || echo 202) '{"id":"j1","state":"queued"}' ;;
  */v1/rollback) reply 202 '{"id":"j2","state":"queued"}' ;;
  */v1/status) reply 200 "{\"current\":{\"sha256\":\"\$(cat $tmp/running)\"},\"running\":true}" ;;
esac
reply 404 ''
FAKE
chmod +x $tmp/bin/curl

typeset -g out
run() { # run <args...>: run deploy.sh with the stand-in curl; sets out, returns its status
  : > $tmp/calls
  out=$(PATH=$tmp/bin:$PATH ACTIONS_ID_TOKEN_REQUEST_URL='https://ACTIONS.example/token?x=1' ACTIONS_ID_TOKEN_REQUEST_TOKEN=t \
    UNION_TENANT_ID=tenant-placeholder UNION_CLIENT_ID=app-placeholder UNION_API_AUDIENCE=api://example \
    UNION_DEPLOY_URL=https://union.example.com UNION_IMAGES_URL=https://store.example.com/images UNION_TAG='v 1/2' UNION_WAIT_SECONDS=5 UNION_SHOW_LOG=${show:-failure} \
    bash $script "$@" 2>&1) 
}
check() { # check <pass|fail> <description> <command...>
  local expect=$1 desc=$2; shift 2
  local rc=0
  total+=1
  "$@" || rc=$?
  if [[ $expect == pass && $rc -eq 0 ]] || [[ $expect == fail && $rc -ne 0 ]]; then print -- "ok   $desc"; else print -- "FAIL $desc"; failures+=1; fi
}
has() { [[ $out == *$1* ]] }
called() { grep -q -- "$1" $tmp/calls }

print -rn -- "archive bytes" > $tmp/app.tar.gz
sha=$(sha256sum $tmp/app.tar.gz | cut -d' ' -f1)

# helpers
check pass "the payload of a jwt is read" bash -c "source $script; [[ \$(jwt_payload '$jwt' | jq -r .oid) == $oid ]]"
check pass "the blob name has the one accepted shape (odd tag characters are replaced)" bash -c "source $script; [[ \$(blob_name $oid 'v 1/2' $sha) == $oid/v-1-2-$sha.tar.gz ]]"
check pass "a tag that does not start with a letter or digit gets a prefix" bash -c "source $script; [[ \$(blob_name $oid '-x' $sha) == $oid/v-x-$sha.tar.gz ]]"
check pass "an overlong tag is cut" bash -c "source $script; n=\$(blob_name $oid $(printf 'a%.0s' {1..300}) $sha); (( \${#n} < 220 ))"

# a good deployment
print healthy > $tmp/state; print -rn $sha > $tmp/running
check pass "a deployment that turns healthy and runs the uploaded archive succeeds" run deploy $tmp/app.tar.gz
check pass "it uploaded under the identity's own prefix with one PUT" called "PUT https://store.example.com/images/$oid/v-1-2-$sha.tar.gz"
check pass "the object id is masked" has "::add-mask::$oid"
check fail "no other output line carries the object id" bash -c 'printf "%s\n" "$1" | grep -v "^::add-mask::" | grep -qF -- "$2"' _ "$out" $oid
check pass "it asked for the deployment with the blob and the hash" called "POST https://union.example.com/v1/deployments .*\"sha256\":\"$sha\""
check fail "a healthy deployment prints no log by default (a public CI log stays clean)" has "migrate: ok"
show=always run deploy $tmp/app.tar.gz
check pass "show-log always prints the job log" has "migrate: ok"
show=failure
check fail "it never read or listed the container (only one blob call)" bash -c "[[ \$(grep -c store.example.com $tmp/calls) != 1 ]]"

# the platform runs something else than what was built
printf "%064d" 0 > $tmp/running
check fail "a different running archive fails the job" run deploy $tmp/app.tar.gz
check pass "and says why" has "different archive"
print -rn $sha > $tmp/running

# failures
print failed > $tmp/state
check fail "a failed deployment fails the job" run deploy $tmp/app.tar.gz
check pass "the log is printed on failure" has "migrate: ok"
show=never run deploy $tmp/app.tar.gz || true
check fail "show-log never keeps the log out even on failure" has "migrate: ok"
show=failure
print rolled-back > $tmp/state
check fail "a rolled-back deployment fails the job" run deploy $tmp/app.tar.gz
print healthy > $tmp/state
print 403 > $tmp/put-code
check fail "a refused upload fails before any deployment is asked for" run deploy $tmp/app.tar.gz
check fail "and no deployment was requested" called "POST https://union.example.com/v1/deployments"
rm $tmp/put-code
print 409 > $tmp/create-code
check fail "a refused deployment fails" run deploy $tmp/app.tar.gz
check pass "with a hint about the status" has "409"
rm $tmp/create-code
check fail "a missing archive fails" run deploy $tmp/none.tar.gz
check fail "an unknown command fails" run explode

# rollback and status
print healthy > $tmp/state
check pass "rollback asks for no job id and reports the status" run rollback
check pass "  via POST /v1/rollback" called "POST https://union.example.com/v1/rollback"
run status
check pass "status output names the archive" has "$sha"
check pass "the help text prints" run -h

print -- "$total checks, $failures failed"
(( failures == 0 ))
