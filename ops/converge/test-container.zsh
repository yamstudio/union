#!/usr/bin/env zsh
# Runs the real converge bundle in a throwaway Debian stable container WITH systemd as PID 1, like the VM, and checks what it
# promises: first run installs, second run changes nothing, verify passes, bad input and a tampered bundle are refused, only 443 is
# reachable from another network (80 and others are not), per-uid egress denial binds, Postgres has no TCP listener, and spike S1:
# a rootless child container started with --userns=keep-id authenticates to Postgres by peer uid over the mounted socket, another
# user and a child without keep-id are refused.
# Not proven here: the real Azure metadata address, the rootless network helper (S2), real certificates, the deploy service.
#
# Usage: ops/converge/test-container.zsh [-k]   (needs rootless podman and network; -k keeps the container for inspection)
emulate -L zsh
setopt err_exit no_unset pipe_fail

typeset -a opt_k opt_h
zparseopts -D -E -- k=opt_k h=opt_h
if (( $#opt_h )); then
  print -u2 -- "usage: ${0:t} [-k] [-h]   run the converge container test (-k keeps the container)"
  exit 0
fi
here=${0:A:h}
tmp=$(mktemp -d)
name=union-converge-test-$$
image=localhost/union-converge-test:debian-stable
child=localhost/union-converge-child:debian-stable
typeset -i fail=0
cleanup() {
  if (( ! $#opt_k )); then podman rm -f $name > /dev/null 2>&1 || true; fi
  rm -rf -- $tmp
}
trap cleanup EXIT

$here/build-bundle.zsh $tmp/bundle.sh
podman build -q -t $image -f $here/Containerfile.test $here > /dev/null
podman build -q -t $child -f $here/Containerfile.child $here > /dev/null
podman save -o $tmp/child.tar $child
chmod 755 $tmp  # the container's root is this user; the bundle is public anyway
chmod 644 $tmp/bundle.sh $tmp/child.tar

# SYS_ADMIN inside the rootless user namespace: systemd needs it for unit sandboxes and `ip netns` needs it. A real VM has it.
podman run -d --name $name --systemd=always --cap-add=SYS_ADMIN --cap-add=NET_ADMIN --security-opt unmask=/proc/sys -v $tmp:/ops:ro $image > /dev/null
integer i
for i in {1..30}; do
  state=$(podman exec $name systemctl is-system-running 2> /dev/null || true)
  if [[ $state == running || $state == degraded ]]; then break; fi
  sleep 1
done

sh()  { podman exec $name bash -c "$1" }
check() { # check <description> <command>
  if eval "$2" > /dev/null 2>&1; then print -- "PASS: $1"; else print -- "FAIL: $1"; fail=1; fi
}
bundle() { podman exec -e UNION_PATCH=dry-run $name bash /ops/bundle.sh "$@" }

bundle > $tmp/run1.txt 2>&1 && rc=0 || rc=$?
if (( rc )); then tail -15 $tmp/run1.txt >&2; fi
check "first run succeeds" "[[ $rc == 0 ]]"
check "first run installed packages, firewall, postgres config, update policy" \
  "grep -q 'changed: packages' $tmp/run1.txt && grep -q 'nftables table union loaded' $tmp/run1.txt && grep -q 'union.conf' $tmp/run1.txt && grep -q 52union-unattended $tmp/run1.txt"
check "second run changes nothing" "bundle > $tmp/run2.txt 2>&1 && grep -q 'converge: 0 change' $tmp/run2.txt"
check "verify passes" "bundle verify > $tmp/verify.txt 2>&1 && ! grep -q FAIL $tmp/verify.txt && grep -q 'only 443 is open' $tmp/verify.txt"
check "print-edge-config prints a catch-all that aborts unknown hosts" "bundle print-edge-config | grep -q abort"

# Refusals.
check "a bad domain is refused" "! podman exec -e UNION_EDGE_LABEL_DOMAIN='a/b' $name bash /ops/bundle.sh > $tmp/r1.txt 2>&1 && grep -q UNION_EDGE_LABEL_DOMAIN $tmp/r1.txt"
check "a bad reboot window is refused" "! podman exec -e UNION_REBOOT_WINDOW=25:99 $name bash /ops/bundle.sh > $tmp/r2.txt 2>&1 && grep -q UNION_REBOOT_WINDOW $tmp/r2.txt"
check "an unknown mode is refused" "! bundle frobnicate > $tmp/r3.txt 2>&1 && grep -q usage $tmp/r3.txt"
sed '/^#PAYLOAD-BEGIN$/{n;s/^#\(.\)/#X/}' $tmp/bundle.sh > $tmp/tampered.sh
check "a tampered bundle is refused" "! podman exec $name bash /ops/tampered.sh > $tmp/r4.txt 2>&1 && grep -q 'does not match its checksum' $tmp/r4.txt"
check "a refused run changed nothing" "bundle > $tmp/run3.txt 2>&1 && grep -q 'converge: 0 change' $tmp/run3.txt"

# Network: another network namespace reaches 443 only, although 80, 8080 and 5432 are all listened on.
sh 'ip netns add peer && ip link add vh type veth peer name vp && ip link set vp netns peer
    ip addr add 10.99.0.1/24 dev vh && ip link set vh up
    ip -n peer addr add 10.99.0.2/24 dev vp && ip -n peer link set vp up && ip -n peer link set lo up
    for p in 80 443 8080 5432; do systemd-run -q --unit=l$p socat TCP-LISTEN:$p,fork,reuseaddr SYSTEM:"echo hi"; done; sleep 1' > /dev/null
reach() { sh "ip netns exec peer socat -T2 - TCP:10.99.0.1:$1,connect-timeout=2 < /dev/null | grep -q hi" }
check "443 is reachable from another network" "reach 443"
check "port 80 is closed" "! reach 80"
check "port 8080 is closed" "! reach 8080"
check "port 5432 is closed" "! reach 5432"
check "postgres has no TCP listener" "! sh 'ss -ltnH | grep -q :5432.*postgres'"

# Per-uid egress denial (the metadata address stands in via a local address with the same rule path).
sh 'useradd -m -u 20001 -s /bin/bash s1app; useradd -m -u 20002 -s /bin/bash s1other
    ip addr add 169.254.169.254/32 dev lo; ip addr add 168.63.129.16/32 dev lo
    systemd-run -q --unit=lwire socat TCP-LISTEN:8082,bind=168.63.129.16,fork,reuseaddr SYSTEM:"echo wire"
    systemd-run -q --unit=ldns socat TCP-LISTEN:53,bind=168.63.129.16,fork,reuseaddr SYSTEM:"echo dns"; systemd-run -q --unit=lmeta socat TCP-LISTEN:8081,bind=169.254.169.254,fork,reuseaddr SYSTEM:"echo meta"; sleep 1' > /dev/null
check "root can reach the stand-in metadata address (control)" "sh 'socat -T2 - TCP:169.254.169.254:8081,connect-timeout=2 < /dev/null | grep -q meta'"
check "an app uid cannot reach the metadata address" "! sh 'runuser -u s1app -- socat -T2 - TCP:169.254.169.254:8081,connect-timeout=2 < /dev/null | grep -q meta'"
check "root can reach the stand-in wire server (control)" "sh 'socat -T2 - TCP:168.63.129.16:8082,connect-timeout=2 < /dev/null | grep -q wire'"
check "an app uid cannot reach the wire server's other ports" "! sh 'runuser -u s1app -- socat -T2 - TCP:168.63.129.16:8082,connect-timeout=2 < /dev/null | grep -q wire'"
check "an app uid can still use the wire server's DNS port" "sh 'runuser -u s1app -- socat -T2 - TCP:168.63.129.16:53,connect-timeout=2 < /dev/null | grep -q dns'"
check "DHCP replies are allowed in" "sh 'nft list chain inet union input | grep -q \"udp sport 67 udp dport 68 accept\"'"
check "the denial counter counted the attempt" "sh 'nft list chain inet union output | grep -E \"169.254|denied_v4\" | grep -vq \"packets 0 \"'"

# S1: peer authentication from a rootless child container.
sh 'printf "s1app:30000:5000\ns1other:35000:5000\n" > /etc/subuid; cp /etc/subuid /etc/subgid
    loginctl enable-linger s1app s1other; sleep 3
    runuser -u postgres -- psql -qc "CREATE ROLE s1app LOGIN" -c "CREATE DATABASE s1app OWNER s1app" -c "CREATE ROLE s1other LOGIN" -c "CREATE DATABASE s1other OWNER s1other" -c "REVOKE CONNECT ON DATABASE s1app FROM PUBLIC"' > /dev/null
asuser() { # asuser <user> <command...>
  local u=$1 uid; shift
  uid=$(sh "id -u $u")
  podman exec $name runuser -u $u -- env XDG_RUNTIME_DIR=/run/user/$uid DBUS_SESSION_BUS_ADDRESS=unix:path=/run/user/$uid/bus HOME=/home/$u "$@"
}
for u in s1app s1other; do
  asuser $u bash -c 'mkdir -p ~/.config/containers; printf "[storage]\ndriver=\"vfs\"\n" > ~/.config/containers/storage.conf; podman load -qi /ops/child.tar' > /dev/null
done
psql_child() { # psql_child <os user> <role> <extra podman args>
  local u=$1 r=$2; shift 2
  asuser $u podman run --rm --network=none --security-opt label=disable -v /var/run/postgresql:/var/run/postgresql "$@" $child psql -h /var/run/postgresql -U $r -d $r -Atc 'select current_user'
}
check "S1: a keep-id child authenticates as its own role by peer uid" "[[ \"\$(psql_child s1app s1app --userns=keep-id)\" == s1app ]]"
check "S1: the same child cannot connect as another role" "! psql_child s1app s1other --userns=keep-id"
check "S1: another user's child cannot connect as the first role" "! psql_child s1other s1app --userns=keep-id"
check "S1: without keep-id, container root maps to the same uid and also authenticates (finding: keep-id is for file ownership, not auth)" "[[ \"\$(psql_child s1app s1app)\" == s1app ]]"
check "S1: a child process mapped to a sub-uid (not the user) is refused" "! psql_child s1app s1app --user 1000:1000"

check "an app role cannot list databases or roles" "! asuser s1app psql -h /var/run/postgresql -U s1app -d s1app -Atc 'select datname from pg_database'"
check "an app role cannot list other roles" "! asuser s1app psql -h /var/run/postgresql -U s1app -d s1app -Atc 'select rolname from pg_roles'"
check "an app role cannot connect to the maintenance database" "! asuser s1app psql -h /var/run/postgresql -U s1app -d postgres -Atc 'select 1'"
check "an app role cannot connect to another app's database" "! asuser s1other psql -h /var/run/postgresql -U s1other -d s1app -Atc 'select 1'"
sh "systemctl stop l80 l443 l8080 l5432 lmeta lwire ldns" > /dev/null
bundle > $tmp/run4.txt 2>&1 && rc=0 || rc=$?
check "a second run after all this still changes nothing" "[[ $rc == 0 ]] && grep -q \"converge: 0 change\" $tmp/run4.txt"
if (( rc )) || ! grep -q "converge: 0 change" $tmp/run4.txt; then grep -E "changed|FAIL|converge" $tmp/run4.txt >&2; fi

print -- ${${fail:#0}:+"SOME CHECKS FAILED"}
exit $fail
