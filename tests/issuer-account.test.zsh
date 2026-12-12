#!/usr/bin/env zsh
# Static checks on the federation issuer's public account (WORKERS.md, RUNBOOK.md section 14). Whoever can write the key list decides which
# key Entra trusts, so the host's identity must hold no role on that account, and it must be the only public thing: the main account stays
# closed. A plan cannot show the absence of a grant a later edit adds, so the text of both layers is checked here.
emulate -L zsh
setopt err_exit no_unset pipe_fail

root=${0:A:h:h}
typeset -i failures=0
check() { # description, command
  if eval "$2"; then
    print -- "ok   $1"
  else
    print -- "FAIL $1"
    failures+=1
  fi
}

platform=$root/infra/platform
identity=$root/infra/identity
check "the issuer account is opt-in" "grep -q 'count = var.issuer_account' $platform/main.tf && grep -A3 'variable \"issuer_account\"' $platform/variables.tf | grep -q bool"
check "the issuer account allows no keys or shared access signatures" "awk '/resource \"azurerm_storage_account\" \"issuer\"/,/^}/' $platform/main.tf | grep -q 'shared_access_key_enabled *= false'"
check "the main account still allows no public blobs" "awk '/resource \"azurerm_storage_account\" \"main\"/,/^}/' $platform/main.tf | grep -q 'allow_nested_items_to_be_public *= false'"
check "only the issuer container is public, and only for blobs" "[[ \$(grep -c 'container_access_type *= *\"blob\"' $platform/main.tf) == 1 ]] && ! grep -q 'container_access_type *= *\"container\"' $platform/main.tf"
check "no role assignment in either layer mentions the issuer account or container" "! awk '/resource \"azurerm_role_assignment\"/,/^}/' $platform/*.tf $identity/*.tf | grep -qi 'issuer'"
(( failures == 0 ))
