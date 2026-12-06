#!/usr/bin/env zsh
# Blocks commits that look like they contain tenant data, secrets or a registry of apps.
# This repository is public. Default: checks what is staged. -a: every tracked file. -h: help.
# It never prints matched content, only the file and the reason.
# Real private terms (names, domains, codenames) live OUTSIDE the tree, one per line, in
# ${XDG_CONFIG_HOME:-~/.config}/union/private-terms (override with UNION_PRIVATE_TERMS); matched case-insensitively
# as plain strings. Without that file only the pattern rules run (CI has no private terms).
main() {
  emulate -L zsh
  setopt err_exit no_unset pipe_fail

  typeset -a opt_h opt_a files bad
  zparseopts -D -E -- h=opt_h a=opt_a
  if (( $#opt_h )); then
    print -u2 -- "usage: ${0:t} [-a] [-h]"
    print -u2 -- "  checks staged changes (or all tracked files with -a) for data, secret and registry patterns"
    return 0
  fi
  if ! git rev-parse --git-dir >/dev/null 2>&1; then
    print -u2 -- "check-no-data: not inside a git repository"
    return 2
  fi
  cd "$(git rev-parse --show-toplevel)"

  if (( $#opt_a )); then
    files=( ${(f)"$(git -c core.quotepath=off ls-files)"} )
  else
    files=( ${(f)"$(git -c core.quotepath=off diff --cached --name-only --diff-filter=ACMR)"} )
  fi

  local terms_file=${UNION_PRIVATE_TERMS:-${XDG_CONFIG_HOME:-$HOME/.config}/union/private-terms}
  typeset -a terms
  if [[ -r $terms_file ]]; then
    terms=( ${(f)"$(grep -v -e '^[[:space:]]*#' -e '^[[:space:]]*$' -- $terms_file || true)"} )
  fi

  # Path rules: regex, reason.
  typeset -a path_rules=(
    '(^|/)\.env(\.[^/]*)?$'                   'environment file'
    '\.(pem|pfx|p12|key|kdbx)$'               'key or certificate file'
    '\.tfvars$'                               'Terraform variables file (environment-specific values)'
    '(^|/)backend\.hcl$'                      'Terraform backend config (environment-specific names)'
    '\.tfstate(\.[^/]*)?$'                    'Terraform state'
    '(^|/)\.terraform/'                       'Terraform working directory'
    '(^|/)(apps|tenants|registry)\.(json|ya?ml|toml|csv|tf)$' 'looks like a list or registry of apps (union keeps none)'
    '(^|/)(apps|tenants)/'                    'per-app directory (union keeps no per-app entries)'
  )
  # Content rules: grep flags, regex, reason. Matched lines are never printed.
  typeset -a content_rules=(
    '-E'  'eyJ[A-Za-z0-9_-]{10,}\.eyJ[A-Za-z0-9_-]{10,}'  'looks like a JWT or access token'
    '-E'  '[Bb]earer[[:space:]]+[A-Za-z0-9._~+/=-]{20,}'  'looks like a bearer token'
    '-E'  '-----BEGIN [A-Z ]*PRIVATE KEY-----'            'private key'
    '-iE' '(tenant|client|subscription|object|principal)[a-z_ -]*[=:"[:space:]]+[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}' 'tenant, client, subscription or object id'
    '-iE' '/subscriptions/[0-9a-f]{8}-'                   'Azure resource id'
    '-E'  '(Password|Pwd)=[^;[:space:]]{4,}'              'looks like a connection string password'
    '-E'  '(AccountKey|SharedAccessSignature|sig)=[A-Za-z0-9%+/=]{20,}' 'looks like a storage key or SAS'
    '-iE' '[A-Za-z0-9-]+\.(database\.windows|azurewebsites|blob\.core\.windows|vault\.azure|cloudapp\.azure)\.(net|com)' 'names an Azure host'
    '-E'  '\$[0-9][0-9.,]*[[:space:]]*(/|per[[:space:]]|a[[:space:]])?[[:space:]]*(mo|month|yr|year|hour|hr|day)\b' 'looks like a spend figure'
    '-iE' '[0-9]+(\.[0-9]+)?[[:space:]]*(usd|dollars)\b'  'looks like a spend figure'
  )

  local f text i
  for f in $files; do
    for (( i = 1; i <= $#path_rules; i += 2 )); do
      if [[ $f =~ ${path_rules[i]} && $f != *.example ]]; then
        bad+=( "$f: ${path_rules[i+1]}" )
      fi
    done

    # The guard and its tests necessarily contain the patterns.
    if [[ $f == scripts/check-no-data.zsh || $f == tests/guard.test.zsh ]]; then
      continue
    fi
    if (( $#opt_a )); then
      text="$(grep -I '' -- $f 2>/dev/null || true)"
    else
      text="$(git diff --cached -U0 --no-color -- $f | grep '^+' | grep -v '^+++ ' || true)"
    fi
    [[ -n $text ]] || continue

    for (( i = 1; i <= $#content_rules; i += 3 )); do
      if print -r -- $text | grep ${content_rules[i]} -q -- ${content_rules[i+1]}; then
        # Placeholder all-zero ids are fine.
        if [[ ${content_rules[i+2]} == 'tenant, client, subscription or object id' ]]; then
          if ! print -r -- $text | grep -iE -- ${content_rules[i+1]} | grep -qvE '0{8}-0{4}-0{4}-0{4}-0{12}'; then
            continue
          fi
        fi
        bad+=( "$f: ${content_rules[i+2]}" )
      fi
    done

    # E-mail addresses, except the bot and no-reply addresses and example domains.
    if print -r -- $text | grep -oE '[A-Za-z0-9._%+-]+@[A-Za-z0-9.-]+\.[A-Za-z]{2,}' \
        | grep -qvE '@(example\.[a-z]+|users\.noreply\.github\.com|anthropic\.com)$'; then
      bad+=( "$f: contains an e-mail address" )
    fi

    # IPv4 addresses, except unspecified, loopback, the reserved private, shared (CGNAT) and link-local ranges, Azure's public wire-server
    # address, and documentation ranges.
    if print -r -- $text | grep -oE '\b([0-9]{1,3}\.){3}[0-9]{1,3}\b' \
        | grep -qvE '^(0\.0\.0\.0|127\.|10\.|192\.168\.|172\.(1[6-9]|2[0-9]|3[01])\.|100\.(6[4-9]|[7-9][0-9]|1[01][0-9]|12[0-7])\.|169\.254\.|168\.63\.129\.16$|192\.0\.2\.|198\.51\.100\.|203\.0\.113\.)'; then
      bad+=( "$f: contains an IP address" )
    fi

    for t in $terms; do
      if print -r -- $text | grep -qiF -- $t; then
        bad+=( "$f: contains a term from the private-terms list" )
      fi
    done
  done

  if (( $#bad )); then
    print -u2 -- "check-no-data: blocked. This repository is public; tenant data, secrets and per-app entries must never be committed."
    print -u2 -- "  ${(F)bad}"
    print -u2 -- "Fix the files (use example hosts and placeholders). Do not bypass this check."
    return 1
  fi
}
main "$@"
