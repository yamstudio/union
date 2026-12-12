#!/usr/bin/env zsh
# Static checks on the units converge writes. The deploy helper starts rootless containers (the migration) as its own children, so its
# sandbox must not hide any part of /proc: the kernel then refuses the new proc mount a container needs. The container test cannot
# show this (the nested container does not apply it the way a real host does), so the unit text is checked here.
# It must not have a private /tmp either: a user's rootless podman can outlive the unit inside the unit's mount namespace.
emulate -L zsh
setopt err_exit no_unset pipe_fail

converge=${0:A:h:h}/ops/converge/converge.sh
unit=$(sed -n '/write_file \/etc\/systemd\/system\/union-deploy-helper\.service /,/^UNIT$/p' $converge)
typeset -i failures=0
if [[ $unit != *ExecStart=/opt/union/bin/union-deploy-helper* ]]; then
  print -- "FAIL the helper unit was not found in converge.sh"
  exit 1
fi
for directive in ProtectKernelLogs ProtectKernelTunables ProtectProc ProcSubset InaccessiblePaths PrivateTmp; do
  if [[ $unit == *$'\n'$directive=* ]]; then
    print -- "FAIL the helper unit sets $directive"
    failures+=1
  else
    print -- "ok   the helper unit does not set $directive"
  fi
done
(( failures == 0 ))
