#!/usr/bin/env zsh
# Tests for scripts/check-no-data.zsh. Bad strings are assembled at runtime and are invented.
emulate -L zsh
setopt err_exit no_unset pipe_fail

typeset -g guard=${0:A:h:h}/scripts/check-no-data.zsh
typeset -gi failures=0 total=0
typeset -ga dirs=()
typeset -g out
trap 'rm -rf -- $dirs' EXIT
export UNION_PRIVATE_TERMS=/nonexistent

fresh_repo() {
  local d
  d="$(mktemp -d)"
  dirs+=( $d )
  builtin cd $d
  git init -q -b master .
}

stage() {  # stage <path> <content>
  mkdir -p -- ${1:h}
  print -r -- "$2" > $1
  git add -- $1
}

check() {  # check <pass|fail> <description> [guard args]
  local expect=$1 desc=$2; shift 2
  local rc=0
  total+=1
  out="$($guard "$@" 2>&1)" || rc=$?
  if [[ $expect == pass && $rc -eq 0 ]] || [[ $expect == fail && $rc -eq 1 ]]; then
    print -- "ok   $desc"
  else
    print -- "FAIL $desc (expected $expect, exit $rc)"
    failures+=1
  fi
}

guid="12345678-1234-1234-1234-1234567890ab"
jwt="eyJ""hbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9.eyJ""zdWIiOiIxMjM0NTY3ODkwIn0"

fresh_repo; stage README.md "just words about example.com and 127.0.0.1"
check pass "clean change"

fresh_repo; stage .env "A=1";                    check fail "env file"
fresh_repo; stage .env.example "A=";             check pass "env example file"
fresh_repo; stage infra/prod.tfvars "a = 1";     check fail "tfvars"
fresh_repo; stage infra/prod.tfvars.example "a"; check pass "tfvars example"
fresh_repo; stage backend.hcl "a = 1";           check fail "backend.hcl"
fresh_repo; stage x/terraform.tfstate "{}";      check fail "state"
fresh_repo; stage apps.yml "a: 1";               check fail "registry-shaped file"
fresh_repo; stage tenants/one.md "x";            check fail "per-app directory"
fresh_repo; stage docs/apps-overview.md "x";     check pass "similar name that is not a registry"

fresh_repo; stage a.md "tenant_id = $guid";      check fail "tenant id"
fresh_repo; stage a.md "tenant_id = 00000000-0000-0000-0000-000000000000"; check pass "all-zero placeholder id"
fresh_repo; stage a.md "id $guid"
check pass "bare guid without a tenant-ish word"
fresh_repo; stage a.md "/subscriptions/$guid/resourceGroups/x"; check fail "azure resource id"
fresh_repo; stage a.md "token $jwt";             check fail "jwt"
fresh_repo; stage a.md "Authorization: Bearer abcdefghijklmnopqrstuvwxyz0123"; check fail "bearer"
fresh_repo; stage a.md "-----BEGIN ""RSA PRIVATE KEY-----"; check fail "private key"
fresh_repo; stage a.md "Server=x;Pass""word=hunter22"; check fail "connection password"
fresh_repo; stage a.md "host acme.data""base.windows.net";  check fail "azure sql host"
fresh_repo; stage a.md "host acme.azure""websites.net";     check fail "app service host"
fresh_repo; stage a.md "host acme.eastus2.cloud""app.azure.com"; check fail "cloudapp host"
fresh_repo; stage a.md "host app.example.com";   check pass "example host"
fresh_repo; stage a.md 'costs $12 per month';    check fail "spend figure (monthly)"
fresh_repo; stage a.md 'about 40 USD';           check fail "spend figure (usd)"
fresh_repo; stage a.zsh 'print $1 and ${2}';     check pass "shell positional args"
fresh_repo; stage a.md "mail me@private.test";   check fail "email"
fresh_repo; stage a.md "mail noreply@anthropic.com or a@example.org"; check pass "allowed emails"
fresh_repo; stage a.md "ip 20.30.40.50";         check fail "public ip"
fresh_repo; stage a.md "ip 127.0.0.1 10.0.0.4 169.254.169.254 203.0.113.9"; check pass "allowed ips"
fresh_repo; stage a.md "deny 172.16.0.0 172.31.1.1 100.64.0.0 100.127.255.255 169.254.0.0 168.63.129.16"; check pass "reserved ranges and the wire server"
fresh_repo; stage a.md "host 172.32.0.1";    check fail "just outside 172.16/12"
fresh_repo; stage a.md "host 100.128.0.1";   check fail "just outside 100.64/10"
fresh_repo; stage a.md "host 168.63.129.17"; check fail "next to the wire server"
fresh_repo; stage a.md "host 8.8.8.8";       check fail "a public address"

# private-terms list
local terms=$(mktemp); dirs+=( $terms )
printf "# comment\nSecretCodename\n" > $terms
fresh_repo; stage a.md "about secretcodename here"
export UNION_PRIVATE_TERMS=$terms
check fail "private term (case-insensitive)"
fresh_repo; stage a.md "nothing"
check pass "private terms present but not matched"
export UNION_PRIVATE_TERMS=/nonexistent

# -a scans tracked files, default scans only staged additions
fresh_repo; stage a.md "ok"; git -c user.name=t -c user.email=t@example.com commit -qm base
print -r -- "tenant_id = $guid" > a.md
check pass "unstaged change is not checked"
check fail "tracked change is checked with -a" -a
git checkout -q -- a.md
check pass "-a on a clean tree" -a

# the matched content is never printed
fresh_repo; stage a.md "tenant_id = $guid"
check fail "blocked change"
if [[ $out == *$guid* ]]; then print -- "FAIL output printed the matched content"; failures+=1; else print -- "ok   output does not print matches"; fi

print -- "$total checks, $failures failed"
(( failures == 0 ))
