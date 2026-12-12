#!/usr/bin/env zsh
# Runs the real converge bundle in a throwaway Debian stable container WITH systemd as PID 1, like the VM, and checks what it
# promises: first run installs, second run changes nothing, verify passes, bad input and a tampered bundle are refused, only 443 is
# reachable from another network (80 and others are not), per-uid egress denial binds, Postgres has no TCP listener, and spike S1:
# a rootless child container started with --userns=keep-id authenticates to Postgres by peer uid over the mounted socket, another
# user and a child without keep-id are refused.
# It also drives a fake namespace through the real deploy services, installed by converge and reached through the edge (deploy/cmd/e2estub
# stands in only for Entra's key endpoint, the storage service and the instance identity): first deploy, a second deploy, a failed health check restoring the previous version, a failed
# migration, rollback, a label conflict, token forgeries over HTTP, and a failed first deployment that must not keep running.
# Not proven here: the real Azure metadata address, the rootless network helper (S2), real certificates and CDN.
#
# Usage: ops/converge/test-container.zsh [-k]   (needs rootless podman and network; -k keeps the container for inspection)
emulate -L zsh
setopt err_exit no_unset pipe_fail
zmodload zsh/datetime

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
# The deploy harness and the fake app, as static binaries (Go runs in a container: it is not installed on the dev host).
mkdir -p $tmp/bin $tmp/appctx $tmp/blobs
gover=$(sed -n 's/^toolchain go//p' ${here:h:h}/deploy/go.mod)
podman run --rm -v ${here:h:h}/deploy:/src:ro,Z -v $tmp/bin:/out:Z -e CGO_ENABLED=0 -e GOCACHE=/tmp/gocache -e GOMODCACHE=/tmp/gomod -w /src \
  docker.io/library/golang:$gover sh -c 'for c in e2estub e2eapp union-deploy-api union-deploy-helper union-healthd union-signer; do go build -o /out/$c ./cmd/$c || exit 1; done' > /dev/null
typeset -A binsha
for b in union-deploy-api union-deploy-helper union-healthd union-signer; do binsha[$b]=$(sha256sum $tmp/bin/$b | cut -d' ' -f1); done
cp $tmp/bin/e2eapp $tmp/appctx/e2eapp
cp $here/e2e-api.sh $tmp/e2e-api.sh
oidA=11111111-1111-4111-8111-111111111111
oidB=22222222-2222-4222-8222-222222222222
mkdir -p $tmp/blobs/$oidA $tmp/blobs/$oidB
typeset -A sha
for spec in v1:e2eapp v2:e2eapp b1:e2eapp s1:e2eapp z1:e2eapp f1:e2efail; do  # version:label
  v=${spec%%:*}
  extra=()
  if [[ $v == b1 ]]; then extra=(--label union.class=batch --label union.memory=1024 --label union.stop-timeout=60); fi
  if [[ $v == s1 ]]; then extra=(--label union.scratch=1); fi
  if [[ $v == z1 ]]; then extra=(--label union.azure=true); fi
  # Every version carries the same tag, as an app's CI does: loading one takes the tag from the one before it.
  podman build -q --no-cache -t localhost/e2eapp:ci --build-arg VERSION=$v --build-arg LABEL=${spec#*:} $extra -f $here/Containerfile.app $tmp/appctx > /dev/null
  podman save --format docker-archive localhost/e2eapp:ci | gzip -n > $tmp/blob-$v.tar.gz
  sha[$v]=$(sha256sum $tmp/blob-$v.tar.gz | cut -d' ' -f1)
  for oid in $oidA $oidB; do cp $tmp/blob-$v.tar.gz $tmp/blobs/$oid/app-$v-${sha[$v]}.tar.gz; done
done
chmod -R a+rX $tmp/blobs $tmp/bin
chmod 755 $tmp  # the container's root is this user; the bundle is public anyway
chmod 644 $tmp/bundle.sh $tmp/child.tar

# SYS_ADMIN inside the rootless user namespace: systemd needs it for unit sandboxes and `ip netns` needs it. A real VM has it.
podman run -d --name $name --systemd=always --cap-add=SYS_ADMIN --cap-add=NET_ADMIN --security-opt unmask=/proc/sys --device /dev/net/tun -v $tmp:/ops:ro $image > /dev/null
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
# A real host's root mount is shared, so mounts that logind makes later (/run/user/<uid>) appear inside sandboxed services. The nested
# container's root is private; without this the sandboxed helper would see an empty /run/user/<uid>.
sh 'mount --make-rshared /' > /dev/null

bundle > $tmp/run1.txt 2>&1 && rc=0 || rc=$?
if (( rc )); then tail -15 $tmp/run1.txt >&2; fi
check "first run succeeds" "[[ $rc == 0 ]]"
check "first run installed packages, firewall, postgres config, update policy" \
  "grep -q 'changed: packages' $tmp/run1.txt && grep -q 'nftables table union loaded' $tmp/run1.txt && grep -q 'union.conf' $tmp/run1.txt && grep -q 52union-unattended $tmp/run1.txt"
check "second run changes nothing" "bundle > $tmp/run2.txt 2>&1 && grep -q 'converge: 0 change' $tmp/run2.txt"
check "verify passes" "bundle verify > $tmp/verify.txt 2>&1 && ! grep -q FAIL $tmp/verify.txt && grep -q 'only 443 is open' $tmp/verify.txt"
check "Postgres has memory reserved all the way up its cgroups, without a restart" "sh 'for g in system.slice system.slice/system-postgresql.slice system.slice/system-postgresql.slice/postgresql@*.service; do [[ \$(cat /sys/fs/cgroup/\$g/memory.low) == 268435456 ]] || exit 1; done'"
check "sshd is disabled and not listening (the image ships it, as the cloud image does)" "! sh 'systemctl is-active --quiet ssh; ss -ltnH | grep -q :22' && grep -q 'ssh.* disabled' $tmp/run1.txt"
check "the resolver drop-in turns off LLMNR and mDNS" "sh 'grep -q LLMNR=no /etc/systemd/resolved.conf.d/50-union.conf && grep -q MulticastDNS=no /etc/systemd/resolved.conf.d/50-union.conf'"
# The listener check: a loopback listener with an interface suffix (what the resolver stub looks like) passes, a wildcard one fails.
sh 'systemd-run -q --unit=lstub socat TCP-LISTEN:5300,bind=127.0.0.53,interface=lo,fork,reuseaddr EXEC:true; sleep 1' > /dev/null
check "a loopback listener with an interface suffix is not a failure" "sh 'ss -ltnH | grep -q 127.0.0.53%lo:5300' && bundle verify > $tmp/vloop.txt 2>&1 && ! grep -q FAIL $tmp/vloop.txt"
sh 'systemctl stop lstub; systemd-run -q --unit=lwild socat TCP-LISTEN:5301,reuseaddr,fork EXEC:true; sleep 1' > /dev/null
check "a wildcard listener fails verify" "! bundle verify > $tmp/vwild.txt 2>&1 && grep -q 'FAIL: no non-loopback TCP listener' $tmp/vwild.txt"
sh 'systemctl stop lwild' > /dev/null
check "print-edge-config prints the edge: closes unknown hosts, requires the client certificate" "bundle print-edge-config | grep -q 'return 444' && bundle print-edge-config | grep -q ssl_verify_client"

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
check "a system user outside the app range cannot reach the metadata address" "! sh 'runuser -u nobody -- socat -T2 - TCP:169.254.169.254:8081,connect-timeout=2 < /dev/null | grep -q meta'"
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
for v in pg_user pg_group pg_stat_database pg_stat_activity; do
  check "an app role cannot read $v (it would name other apps)" "! asuser s1app psql -h /var/run/postgresql -U s1app -d s1app -Atc 'select * from $v'"
done
check "an app role cannot connect to the maintenance database" "! asuser s1app psql -h /var/run/postgresql -U s1app -d postgres -Atc 'select 1'"
check "an app role cannot connect to another app's database" "! asuser s1other psql -h /var/run/postgresql -U s1other -d s1app -Atc 'select 1'"
# Edge (D15): origin key and CSR, certificate and client CA from the owner, nginx requiring the per-zone client certificate.
# Throwaway CAs stand in for the CDN's origin CA and for the owner's per-zone client CA.
sh 'systemctl stop l80 l443 l8080 l5432 lmeta lwire ldns' > /dev/null
check "no origin certificate yet: key and CSR exist, nginx stays stopped" "sh 'test -s /etc/union/tls/origin.key && test -s /etc/union/tls/origin.csr && ! systemctl is-active --quiet nginx && ! ss -ltn | grep -q :443'"
check "the origin key is private to root" "[[ \"\$(sh 'stat -c %a /etc/union/tls/origin.key')\" == 600 ]]"
sh 'mkdir -p /tmp/pki && cd /tmp/pki
    mkca() { openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:prime256v1 -nodes -keyout $1.key -out $1.pem -subj /CN=$1 -days 30 2>/dev/null; }
    mkca oca; mkca cca; mkca wca
    mkclient() { openssl req -new -newkey ec -pkeyopt ec_paramgen_curve:prime256v1 -nodes -keyout $1.key -out $1.csr -subj /CN=$1 2>/dev/null
                 openssl x509 -req -in $1.csr -CA $2.pem -CAkey $2.key -CAcreateserial -days 30 -out $1.pem 2>/dev/null; }
    mkclient client cca; mkclient wrongclient wca
    sign() { # sign <csr> <san> <days> <out>
      openssl x509 -req -in $1 -CA oca.pem -CAkey oca.key -CAcreateserial -days $3 -extfile <(printf "subjectAltName=$2") -out $4 2>/dev/null; }
    sign /etc/union/tls/origin.csr "DNS:*.example.com,DNS:example.com" 30 origin.pem
    sign /etc/union/tls/origin.csr "DNS:*.other.example" 30 origin-wrongname.pem
    sign /etc/union/tls/origin.csr "DNS:*.example.com" 1 origin-short.pem
    openssl req -new -newkey ec -pkeyopt ec_paramgen_curve:prime256v1 -nodes -keyout other.key -out other.csr -subj /CN=x 2>/dev/null
    sign other.csr "DNS:*.example.com" 30 origin-wrongkey.pem
    echo not a certificate > garbage.pem' > /dev/null
edge() { podman exec -e UNION_PATCH=dry-run -e UNION_ORIGIN_CERT_FILE=/tmp/pki/${1} -e UNION_CLIENT_CA_FILE=/tmp/pki/cca.pem $name bash /ops/bundle.sh }
for pair in wrongname:"does not cover" short:"expires within 7 days" wrongkey:"does not match this host" ; do
  check "a ${pair%%:*} origin certificate is refused" "! edge origin-${pair%%:*}.pem > $tmp/e.txt 2>&1 && grep -q '${pair#*:}' $tmp/e.txt"
done
check "a non-certificate is refused" "! edge garbage.pem > $tmp/e.txt 2>&1 && grep -q 'not a certificate' $tmp/e.txt"
check "refusals installed nothing" "! sh 'test -e /etc/union/tls/origin.crt'"
edge origin.pem > $tmp/edge1.txt 2>&1 && rc=0 || rc=$?
if (( rc )); then tail -8 $tmp/edge1.txt >&2; fi
check "a valid certificate and client CA install and start nginx" "[[ $rc == 0 ]] && grep -q 'nginx started' $tmp/edge1.txt && grep -q 'origin certificate has' $tmp/edge1.txt"
check "no private key in any output" "! grep -rq 'PRIVATE KEY' $tmp/edge1.txt $tmp/run1.txt"
curl_edge() { # curl_edge <host> <client> <extra curl args>: through the real edge, trusting only the stand-in origin CA
  local host=$1 client=$2; shift 2
  sh "curl -sS --max-time 8 --cacert /tmp/pki/oca.pem --resolve $host:443:127.0.0.1 ${client:+--cert /tmp/pki/$client.pem --key /tmp/pki/$client.key} $* https://$host/healthz"
}
check "the platform health answers 200 with the per-zone client certificate" "[[ \"\$(curl_edge union.example.com client -o /dev/null -w %{http_code})\" == 200 ]]"
check "no client certificate: the connection is closed" "! curl_edge union.example.com '' -o /dev/null"
check "a client certificate from another CA is refused (never 200)" "[[ \"\$(curl_edge union.example.com wrongclient -o /dev/null -w %{http_code} || true)\" != 200 ]]"
check "an unknown host with a valid client certificate: closed" "! curl_edge other.example.com client -o /dev/null"
check "from another network, the edge answers with the client certificate" "sh 'ip netns exec peer curl -sS --max-time 8 --cacert /tmp/pki/oca.pem --resolve union.example.com:443:10.99.0.1 --cert /tmp/pki/client.pem --key /tmp/pki/client.key -o /dev/null -w %{http_code} https://union.example.com/healthz' | grep -q 200"
check "port 80 stays closed with nginx running" "! reach 80"
check "nginx workers run as the unprivileged edge user" "sh 'ps -o user= -C nginx | sort -u | grep -qx union-edge'"
check "the nginx version is hidden" "! sh 'curl -sSi --max-time 8 --cacert /tmp/pki/oca.pem --resolve union.example.com:443:127.0.0.1 --cert /tmp/pki/client.pem --key /tmp/pki/client.key https://union.example.com/healthz' | grep -qiE 'nginx/'"
check "installing again changes nothing" "edge origin.pem > $tmp/edge2.txt 2>&1 && grep -q 'converge: 0 change' $tmp/edge2.txt"
check "a refused replacement leaves the edge serving" "! edge origin-wrongname.pem > /dev/null 2>&1 && [[ \"\$(curl_edge union.example.com client -o /dev/null -w %{http_code})\" == 200 ]]"

# Certificate and client CA read from storage with the host identity (stubs stand in for the identity endpoint and the blob service).
sh 'mkdir -p /tmp/blob/edge && cd /tmp/pki
    openssl x509 -req -in /etc/union/tls/origin.csr -CA oca.pem -CAkey oca.key -CAcreateserial -days 60 -extfile <(printf "subjectAltName=DNS:*.example.com,DNS:example.com") -out /tmp/blob/edge/origin.pem 2>/dev/null; cp cca.pem /tmp/blob/edge/client-ca.pem
    cat > /tmp/blobd.sh <<"STUB"
read -r method path rest; auth=no
while read -r -t 1 line; do line=${line%$'"'"'\r'"'"'}; [[ -z $line ]] && break; [[ $line == "Authorization: Bearer tok-secret-123" ]] && auth=yes; done
if [[ $auth != yes ]]; then printf "HTTP/1.0 403 Forbidden\r\n\r\n"; elif [[ -f /tmp/blob$path ]]; then printf "HTTP/1.0 200 OK\r\n\r\n"; cat /tmp/blob$path; else printf "HTTP/1.0 404 Not Found\r\n\r\n"; fi
STUB
    cat > /tmp/imds.sh <<"STUB"
while read -r -t 1 line; do [[ ${#line} -le 1 ]] && break; done
printf "HTTP/1.0 200 OK\r\n\r\n{\"access_token\":\"tok-secret-123\",\"expires_in\":\"3600\"}"
STUB
    systemd-run -q --unit=lblobd socat TCP-LISTEN:8090,bind=127.0.0.1,fork,reuseaddr EXEC:"bash /tmp/blobd.sh"
    systemd-run -q --unit=limds socat TCP-LISTEN:8091,bind=127.0.0.1,fork,reuseaddr EXEC:"bash /tmp/imds.sh"; sleep 1' > /dev/null
podman exec -e UNION_PATCH=dry-run -e UNION_EDGE_BLOB_URL=http://127.0.0.1:8090/edge -e UNION_TEST_ALLOW_HTTP=1 -e UNION_TEST_IMDS_URL=http://127.0.0.1:8091/token $name bash /ops/bundle.sh > $tmp/edge3.txt 2>&1 && rc=0 || rc=$?
if (( rc )); then tail -8 $tmp/edge3.txt >&2; fi
check "a replacement certificate read from storage is installed and nginx restarted" "[[ $rc == 0 ]] && grep -q 'changed: /etc/union/tls/origin.crt' $tmp/edge3.txt && grep -q 'nginx restarted' $tmp/edge3.txt"
check "the storage token never reaches an output" "! grep -q tok-secret-123 $tmp/edge3.txt"
check "the edge still answers after the replacement" "[[ \"\$(curl_edge union.example.com client -o /dev/null -w %{http_code})\" == 200 ]]"
# A blob that has not been uploaded yet (404) is not an error: converge succeeds and the installed certificate stays.
sh 'mv /tmp/blob/edge /tmp/blob/edge.away' > /dev/null
podman exec -e UNION_PATCH=dry-run -e UNION_EDGE_BLOB_URL=http://127.0.0.1:8090/edge -e UNION_TEST_ALLOW_HTTP=1 -e UNION_TEST_IMDS_URL=http://127.0.0.1:8091/token $name bash /ops/bundle.sh > $tmp/edge4.txt 2>&1 && rc=0 || rc=$?
if (( rc )); then tail -8 $tmp/edge4.txt >&2; fi
check "an absent certificate blob (404) is not an error and changes nothing" "[[ $rc == 0 ]] && ! grep -q 'origin.crt' $tmp/edge4.txt && ! grep -q 'could not read' $tmp/edge4.txt"
check "the edge still answers with the installed certificate" "[[ \"\$(curl_edge union.example.com client -o /dev/null -w %{http_code})\" == 200 ]]"
sh 'mv /tmp/blob/edge.away /tmp/blob/edge' > /dev/null
sh "systemctl stop lblobd limds" > /dev/null
check "a plain http storage URL is refused" "! podman exec -e UNION_EDGE_BLOB_URL=http://127.0.0.1:8090/edge $name bash /ops/bundle.sh > $tmp/e.txt 2>&1 && grep -q 'https' $tmp/e.txt"


# ---- The deploy path: a fake namespace through the real services ---------------------------------------------------------------
# Converge installs the real parser, helper and healthd from /ops/bin (pinned by sha256). Only three things are stood in for, by
# e2estub: Entra's signing keys and the storage service (HTTPS, a throwaway certificate handed to the services through SSL_CERT_FILE
# in a test-only drop-in) and the instance identity (loopback). Sub-id ranges are small and inside this container's user namespace.
tenant=00000000-0000-0000-0000-000000000000
audid=00000000-0000-0000-0000-0000000000aa
sh 'mkdir -p /var/lib/e2e; systemd-run -q --unit=e2estub /ops/bin/e2estub -blobdir /ops/blobs -out /var/lib/e2e -tenant '$tenant' -aud-uri api://unicorn -oid-a '$oidA' -oid-b '$oidB > /dev/null
for i in {1..30}; do if sh 'test -e /var/lib/e2e/tok/ready'; then break; fi; sleep 1; done
sh 'cp /ops/e2e-api.sh /tmp/e2e-api.sh; chmod 755 /tmp/e2e-api.sh'
depenv=(-e UNION_DEPLOY_TENANT=$tenant -e UNION_DEPLOY_AUDIENCE_URI=api://unicorn -e UNION_DEPLOY_AUDIENCE_ID=$audid
        -e UNION_IMAGES_URL=https://127.0.0.1:8481/images -e UNION_BACKUPS_URL=https://127.0.0.1:8481/backups -e UNION_LOGIN_URL=https://127.0.0.1:8481 -e UNION_IDENTITY_ENDPOINT=http://127.0.0.1:8482/imds
        -e UNION_DEPLOY_BIN_DIR=/ops/bin -e UNION_DEPLOY_SHA256_API=$binsha[union-deploy-api] -e UNION_DEPLOY_SHA256_HELPER=$binsha[union-deploy-helper]
        -e UNION_DEPLOY_SHA256_HEALTHD=$binsha[union-healthd] -e UNION_PATCH=dry-run)
bundle_dep() { podman exec $depenv $name bash /ops/bundle.sh "$@" }
check "a binary that does not match its pinned sha256 is refused" "! podman exec $depenv -e UNION_DEPLOY_SHA256_API=$(printf %064d 0) $name bash /ops/bundle.sh > $tmp/d0.txt 2>&1 && grep -q 'does not match its pinned' $tmp/d0.txt"
check "a plain http images URL is refused" "! podman exec $depenv -e UNION_IMAGES_URL=http://x.example.net/i $name bash /ops/bundle.sh > $tmp/d1.txt 2>&1 && grep -q 'https' $tmp/d1.txt"
bundle_dep > $tmp/dep1.txt 2>&1 && rc=0 || rc=$?
if (( rc )); then tail -15 $tmp/dep1.txt >&2; fi
check "converge with the deploy service installs and starts it" "[[ $rc == 0 ]] && grep -q 'union-deploy-api started' $tmp/dep1.txt && grep -q 'union-deploy-helper started' $tmp/dep1.txt && ! grep -q FAIL $tmp/dep1.txt"
sh 'for u in union-deploy-helper union-deploy-api union-backup; do mkdir -p /etc/systemd/system/$u.service.d; printf "[Service]\nEnvironment=SSL_CERT_FILE=/var/lib/e2e/stub.pem\n" > /etc/systemd/system/$u.service.d/test.conf; done
    printf "ExecStart=\nExecStart=/opt/union/bin/union-deploy-helper -storage-driver vfs -subid-base 40000 -subid-size 2000 -probe-timeout 20s\n" >> /etc/systemd/system/union-deploy-helper.service.d/test.conf
    systemctl daemon-reload; systemctl restart union-deploy-helper union-deploy-api; sleep 2' > /dev/null
check "the deploy parser does not run as root and the helper does" "[[ \"\$(sh 'ps -o user:32= -C union-deploy-api')\" == union-deploy ]] && [[ \"\$(sh 'ps -o user:32= -C union-deploy-helper')\" == root ]]"
check "systemd-analyze rates the parser's sandbox under 3.0" "sh 'systemd-analyze security union-deploy-api.service --no-pager | tail -1' | tee $tmp/sec.txt | grep -qE 'exposure level for [^:]*: ([0-2]\\.[0-9]) '"
print -- "$(<$tmp/sec.txt)"
check "the helper socket is closed to ordinary users" "! sh 'runuser -u s1app -- socat -T2 - UNIX-CONNECT:/run/union/helper.sock < /dev/null'"
check "the parser's user can connect and a malformed request is answered as a failure" "sh 'echo garbage | runuser -u union-deploy -- socat -T3 - UNIX-CONNECT:/run/union/helper.sock' | grep -q '\"failed\":true'"
check "root can open the socket but is never served (the kernel's peer uid is checked)" "[[ -z \"\$(sh 'echo {} | socat -T3 - UNIX-CONNECT:/run/union/helper.sock')\" ]]"
check "no health status yet: /healthz is a bare 503 through the edge" "[[ \"\$(sh 'rm -f /run/union/health; curl -s -o /dev/null -w %{http_code} --cacert /tmp/pki/oca.pem --resolve union.example.com:443:127.0.0.1 --cert /tmp/pki/client.pem --key /tmp/pki/client.key https://union.example.com/healthz')\" == 503 ]]"
sh 'systemctl start union-healthd.service' > /dev/null || true
check "after healthd runs, /healthz is 200 through the edge" "[[ \"\$(sh 'curl -s -o /dev/null -w %{http_code} --cacert /tmp/pki/oca.pem --resolve union.example.com:443:127.0.0.1 --cert /tmp/pki/client.pem --key /tmp/pki/client.key https://union.example.com/healthz')\" == 200 ]]"
check "a stale health status reads as unhealthy" "[[ \"\$(sh 'touch -d \"20 minutes ago\" /run/union/health; curl -s -o /dev/null -w %{http_code} --cacert /tmp/pki/oca.pem --resolve union.example.com:443:127.0.0.1 --cert /tmp/pki/client.pem --key /tmp/pki/client.key https://union.example.com/healthz')\" == 503 ]]"
sh 'systemctl start union-healthd.service' > /dev/null || true
check "the deploy API is not reachable without the client certificate" "! sh 'curl -sS --max-time 8 --cacert /tmp/pki/oca.pem --resolve union.example.com:443:127.0.0.1 https://union.example.com/v1/deployments'"
check "only /healthz and /v1/ are proxied; any other path on the deploy host is closed" "! sh 'curl -sS --max-time 8 --cacert /tmp/pki/oca.pem --resolve union.example.com:443:127.0.0.1 --cert /tmp/pki/client.pem --key /tmp/pki/client.key https://union.example.com/other'"
check "an oversized body is refused at the edge" "[[ \"\$(sh 'head -c 100000 /dev/zero | curl -s -o /dev/null -w %{http_code} --cacert /tmp/pki/oca.pem --resolve union.example.com:443:127.0.0.1 --cert /tmp/pki/client.pem --key /tmp/pki/client.key --data-binary @- https://union.example.com/v1/deployments')\" == 413 ]]"
check "converge with the deploy service again changes nothing" "bundle_dep > $tmp/dep2.txt 2>&1 && grep -q 'converge: 0 change' $tmp/dep2.txt"
api()  { sh "/tmp/e2e-api.sh ${(j: :)${(@qq)@}}" }
body() { # body <version> [env json]
  local v=$1 env=${2:-'{}'}
  print -r -- "{\"blob\":\"$oidA/app-$v-${sha[$v]}.tar.gz\",\"sha256\":\"${sha[$v]}\",\"env\":$env}"
}
bodyB() { local env=${2:-'{}'}; print -r -- "{\"blob\":\"$oidB/app-$1-${sha[$1]}.tar.gz\",\"sha256\":\"${sha[$1]}\",\"env\":$env}" }

# Token forgeries over HTTP: every one is a bare 401 with an empty body, and nothing is created.
for t in none forged_audience forged_issuer forged_role forged_expired forged_user forged_none forged_hs256 forged_key forged_kid; do
  check "forged token '$t' is refused with an empty 401" "[[ \"\$(api call $t POST /v1/deployments '$(body v1)')\" == '401 ' ]]"
done
check "a garbage bearer value is refused" "[[ \"\$(sh \"curl -s -o /dev/null -w %{http_code} --cacert /tmp/pki/oca.pem --resolve union.example.com:443:127.0.0.1 --cert /tmp/pki/client.pem --key /tmp/pki/client.key -H 'Authorization: Bearer x.y.z' -d '{}' https://union.example.com/v1/deployments\")\" == 401 ]]"
check "the forgeries created no user, no unit and no edge block" "! sh 'getent passwd e2eapp; test -e /etc/union/edge.d/e2eapp.conf'"
check "a blob under another namespace's prefix is a 400" "[[ \"\$(api call a POST /v1/deployments '$(bodyB v1)')\" == '400 ' ]]"
check "a body with a bad sha256 is a 400" "[[ \"\$(api call a POST /v1/deployments '{\"blob\":\"$oidA/app-v1-${sha[v1]}.tar.gz\",\"sha256\":\"zz\"}')\" == '400 ' ]]"
check "a protected env key is a 400" "[[ \"\$(api call a POST /v1/deployments '$(body v1 '{"APP_SOCKET":"/x"}')')\" == '400 ' ]]"

# First deployment.
r=$(api deploy a "$(body v1 '{"APP_TENANT":"t-1"}')") || true
print -- "first deploy: $r"
id1=${r#* }
check "first deployment is healthy" "[[ '$r' == healthy* ]]"
check "the namespace user has a uid in the namespace range" "[[ \"\$(sh 'id -u e2eapp')\" == 20000 ]]"
check "sub-id ranges were given to the user" "sh 'grep -q ^e2eapp:40000:2000 /etc/subuid && grep -q ^e2eapp:40000:2000 /etc/subgid'"
check "the app service is active in the user's manager" "asuser e2eapp systemctl --user is-active union-e2eapp.service"
check "the unit is root-owned and not writable by the namespace user" "[[ \"\$(sh 'stat -c %U /etc/systemd/user/union-e2eapp.service')\" == root ]]"
check "the app answers over its socket with the deployed version and the edge's host and scheme" "[[ \"\$(sh 'curl -s --unix-socket /run/apps/e2eapp/app.sock http://x/version')\" == 'v1 host=x proto=' ]]"
check "the app runs as the namespace uid" "[[ \"\$(sh 'curl -s --unix-socket /run/apps/e2eapp/app.sock http://x/whoami')\" == uid=20000 ]]"
check "the migration ran as the namespace user, authenticated to Postgres, and wrote into the data directory" "[[ \"\$(sh 'stat -c %u /srv/apps/e2eapp/migrated-v1')\" == 20000 ]]"
check "the app role owns its database and PUBLIC cannot connect" "sh \"runuser -u postgres -- psql -Atc \\\"select pg_get_userbyid(datdba) from pg_database where datname='e2eapp'\\\" | grep -qx e2eapp && ! runuser -u postgres -- psql -Atc \\\"select 1 from pg_database where datname='e2eapp' and has_database_privilege('public', oid, 'CONNECT')\\\" | grep -q 1\""
check "a pre-migration dump exists, root-only" "[[ \"\$(sh 'ls /var/lib/union/dumps/e2eapp | wc -l; stat -c %a /var/lib/union/dumps/e2eapp/*')\" == $'1\n600' ]]"
# Offsite backup and restore (the stub storage keeps what the helper PUTs): the dump is made by the superuser and the restore runs as the app's own role
# into the same database in one transaction.
check "converge wrote the backup timer, and only because a backups container was configured" "sh 'systemctl is-enabled union-backup.timer'"
sh 'runuser -u e2eapp -- psql -q -h /var/run/postgresql -d e2eapp -c "create table keepme(x int); insert into keepme values (42)"' > /dev/null
sh 'systemctl start union-backup.service' > /dev/null && rc=0 || rc=$?
bk=$(sh 'cd /var/lib/e2e/backups && ls e2eapp/*.dump 2>/dev/null | tail -1')
check "the backup service uploaded a dump under the label, with its sha256 recorded" "[[ $rc == 0 && -n '$bk' && \"\$(sh 'wc -c < /var/lib/e2e/backups/$bk')\" -gt 100 && \"\$(sh 'cat /var/lib/e2e/backups/$bk.sha256 | wc -c')\" == 64 ]]"
check "a second upload of the same name is refused (create only)" "[[ \"\$(sh 'curl -s -o /dev/null -w %{http_code} -X PUT -H \"Authorization: Bearer stub-storage-token\" -H \"If-None-Match: *\" --cacert /var/lib/e2e/stub.pem --data x https://127.0.0.1:8481/backups/$bk')\" == 409 ]]"
sh 'runuser -u e2eapp -- psql -q -h /var/run/postgresql -d e2eapp -c "drop table keepme"' > /dev/null
check "the restore brings the table back" "sh 'SSL_CERT_FILE=/var/lib/e2e/stub.pem /opt/union/bin/union-deploy-helper restore e2eapp $bk' && [[ \"\$(sh 'runuser -u e2eapp -- psql -At -h /var/run/postgresql -d e2eapp -c \"select x from keepme\"')\" == 42 ]]"
check "a restore of another label's backup name is refused" "! sh 'SSL_CERT_FILE=/var/lib/e2e/stub.pem /opt/union/bin/union-deploy-helper restore e2eapp other/20240102T030405.000000006Z.dump'"
check "the token without idtyp is accepted (idtyp is an optional claim)" "[[ \"\$(api call no_idtyp GET /v1/status)\" == 200\ * ]]"
check "the environment file is root:e2eapp 0640" "[[ \"\$(sh 'stat -c %U:%G:%a /etc/union/apps/e2eapp.env')\" == root:e2eapp:640 ]]"
check "the container is read-only, capability-free and memory-limited" "[[ \"\$(asuser e2eapp podman inspect --format '{{.HostConfig.ReadonlyRootfs}} {{.EffectiveCaps}} {{.HostConfig.Memory}} {{.HostConfig.SecurityOpt}}' union-e2eapp)\" == 'true [] 67108864 [no-new-privileges]' ]]"
check "the edge serves the app to the per-zone client certificate, with the host and scheme set by the edge" "[[ \"\$(sh 'curl -sS --max-time 8 --cacert /tmp/pki/oca.pem --resolve e2eapp.example.com:443:127.0.0.1 --cert /tmp/pki/client.pem --key /tmp/pki/client.key https://e2eapp.example.com/version')\" == 'v1 host=e2eapp.example.com proto=https' ]]"
check "the app's own host is closed without the client certificate" "! sh 'curl -sS --max-time 8 --cacert /tmp/pki/oca.pem --resolve e2eapp.example.com:443:127.0.0.1 https://e2eapp.example.com/version'"
check "the edge user can connect to the app socket (S3)" "sh 'runuser -u union-edge -- curl -s --unix-socket /run/apps/e2eapp/app.sock http://x/version | grep -q ^v1'"
check "another namespace's user cannot connect to the app socket (S3)" "! sh 'runuser -u s1app -- curl -s --unix-socket /run/apps/e2eapp/app.sock http://x/version | grep -q ^v1'"
check "another namespace's user cannot read the app's data directory" "! sh 'runuser -u s1app -- ls /srv/apps/e2eapp'"
check "another namespace's user cannot read the app's environment file" "! sh 'runuser -u s1app -- cat /etc/union/apps/e2eapp.env'"
check "the app role cannot connect as another role (peer authentication, from the real unit)" "! sh 'runuser -u e2eapp -- psql -h /var/run/postgresql -U s1app -d s1app -Atc \"select 1\"'"

# Job visibility and the label conflict.
check "another namespace cannot see the job (404, empty)" "[[ \"\$(api call b GET /v1/deployments/$id1)\" == '404 ' ]]"
check "the owner can see it" "[[ \"\$(api call a GET /v1/deployments/$id1)\" == 200\ * ]]"
r=$(api deploy b "$(bodyB v1)") || true
check "a second namespace asking for the same label fails" "[[ '$r' == failed* ]]"
check "the label still belongs to the first namespace and keeps serving" "[[ \"\$(sh 'curl -s --unix-socket /run/apps/e2eapp/app.sock http://x/version')\" == v1* ]] && [[ \"\$(sh 'cat /var/lib/union/state/labels/e2eapp')\" == $oidA ]]"

# Second deployment.
r=$(api deploy a "$(body v2 '{"APP_TENANT":"t-2"}')") || true
print -- "second deploy: $r"
id2=${r#* }
check "second deployment is healthy and serves the new version" "[[ '$r' == healthy* ]] && [[ \"\$(sh 'curl -s --unix-socket /run/apps/e2eapp/app.sock http://x/version')\" == v2* ]]"
check "the second migration ran" "sh 'test -e /srv/apps/e2eapp/migrated-v2'"
check "the new environment replaced the old" "[[ \"\$(sh 'cat /etc/union/apps/e2eapp.env')\" == APP_TENANT=t-2 ]]"
check "the edge now serves the new version" "[[ \"\$(sh 'curl -sS --max-time 8 --cacert /tmp/pki/oca.pem --resolve e2eapp.example.com:443:127.0.0.1 --cert /tmp/pki/client.pem --key /tmp/pki/client.key https://e2eapp.example.com/version')\" == v2* ]]"

# A failed health check restores the previous version (v2), with its own environment.
r=$(api deploy a "$(body v1 '{"APP_FAIL_HEALTH":"1","APP_TENANT":"t-3"}')") || true
print -- "failing deploy: $r"
check "a failed health check ends rolled-back" "[[ '$r' == rolled-back* ]]"
check "the previous version is serving again" "[[ \"\$(sh 'curl -s --unix-socket /run/apps/e2eapp/app.sock http://x/version')\" == v2* ]]"
check "the previous environment is back" "[[ \"\$(sh 'cat /etc/union/apps/e2eapp.env')\" == APP_TENANT=t-2 ]]"
check "the edge still serves the previous version" "[[ \"\$(sh 'curl -sS --max-time 8 --cacert /tmp/pki/oca.pem --resolve e2eapp.example.com:443:127.0.0.1 --cert /tmp/pki/client.pem --key /tmp/pki/client.key https://e2eapp.example.com/version')\" == v2* ]]"

# A failed migration never starts the new image.
r=$(api deploy a "$(body v1 '{"APP_FAIL_MIGRATE":"1"}')") || true
print -- "failing migration: $r"
check "a failed migration fails the job" "[[ '$r' == failed* ]]"
check "the running version is untouched by a failed migration" "[[ \"\$(sh 'curl -s --unix-socket /run/apps/e2eapp/app.sock http://x/version')\" == v2* ]]"
check "the app's environment was not replaced by a failed migration" "[[ \"\$(sh 'cat /etc/union/apps/e2eapp.env')\" == APP_TENANT=t-2 ]]"

# Rollback: the previous good image (v1), as it was deployed.
r=$(api rollback a) || true
print -- "rollback: $r"
check "rollback is healthy and serves the previous image" "[[ '$r' == healthy* ]] && [[ \"\$(sh 'curl -s --unix-socket /run/apps/e2eapp/app.sock http://x/version')\" == v1* ]]"
check "rollback restored the previous environment" "[[ \"\$(sh 'cat /etc/union/apps/e2eapp.env')\" == APP_TENANT=t-1 ]]"
check "status names the running version by the archive hash (v1 after the rollback), previous is v2" "[[ \"\$(api call a GET /v1/status)\" == *'\"current\":{\"sha256\":\"$sha[v1]\"}'* && \"\$(api call a GET /v1/status)\" == *'\"previous\":{\"sha256\":\"$sha[v2]\"}'* ]]"
check "another namespace's status shows none of it" "[[ \"\$(api call b GET /v1/status)\" != *$sha[v1]* ]]"
check "there is no rollback route that takes a job id" "[[ \"\$(api call a POST /v1/deployments/$id2/rollback)\" == '404 ' ]]"
check "the job log is plain text for the owner and a 404 for another namespace" "[[ \"\$(api call a GET /v1/deployments/$id2/log)\" == 200\ * && \"\$(api call b GET /v1/deployments/$id2/log)\" == '404 ' ]]"
check "the image store holds only the current and the previous image (old ones are pruned)" "[[ \"\$(asuser e2eapp podman images -q --no-trunc | sort -u | wc -l)\" -le 2 ]]"

# A first deployment that never becomes healthy must not keep running or be exposed.
r=$(api deploy b "$(bodyB f1 '{"APP_FAIL_HEALTH":"1"}')") || true
print -- "failing first deploy: $r"
check "a failed first deployment fails the job" "[[ '$r' == failed* ]]"
check "it is stopped" "! asuser e2efail systemctl --user is-active union-e2efail.service"
check "it is not enabled at boot" "! sh 'test -e /etc/systemd/user/default.target.wants/union-e2efail.service'"
check "it has no edge block" "! sh 'test -e /etc/union/edge.d/e2efail.conf'"
check "the edge configuration still validates" "sh 'nginx -t'"

# A rebuilt OS disk: the data disk (state, uids, /srv/apps, Postgres) stays; the user, its home and image store, the unit, the
# environment files, the tmpfiles entry, the edge block and the sub-ids are gone. The helper brings the namespace back at start.
sh 'systemctl stop union-deploy-helper; loginctl disable-linger e2eapp; loginctl terminate-user e2eapp || true; sleep 1
    userdel -r -f e2eapp || true; getent group e2eapp > /dev/null && groupdel e2eapp || true
    sed -i "/^e2eapp:/d" /etc/subuid /etc/subgid
    rm -rf /etc/systemd/user/union-e2eapp.service /etc/systemd/user/default.target.wants/union-e2eapp.service /etc/union/apps/e2eapp.env /etc/union/apps/e2eapp.migrate.env /etc/tmpfiles.d/union-e2eapp.conf /etc/union/edge.d/e2eapp.conf /run/apps/e2eapp
    systemctl reload nginx; date +%s > /tmp/rebuilt' > /dev/null
check "the rebuilt host really lost the user, the unit and the edge block" "! sh 'getent passwd e2eapp; test -e /etc/systemd/user/union-e2eapp.service; test -e /etc/union/edge.d/e2eapp.conf; test -d /home/e2eapp'"
sh 'systemctl start union-deploy-helper' > /dev/null
for i in {1..60}; do
  if sh 'journalctl -u union-deploy-helper --since @$(cat /tmp/rebuilt) --no-pager | grep -q "reconcile finished"' 2> /dev/null; then break; fi
  sleep 3
done
check "reconcile finished without errors" "sh 'journalctl -u union-deploy-helper --since @\$(cat /tmp/rebuilt) --no-pager | grep \"reconcile finished\" | grep -vq errors'"
check "the user came back with its old uid and sub-ids" "[[ \"\$(sh 'id -u e2eapp')\" == 20000 ]] && sh 'grep -q ^e2eapp:40000:2000 /etc/subuid && grep -q ^e2eapp:40000:2000 /etc/subgid'"
check "the app runs again with the last-good version and environment" "[[ \"\$(sh 'curl -s --unix-socket /run/apps/e2eapp/app.sock http://x/version')\" == v1* ]] && [[ \"\$(sh 'cat /etc/union/apps/e2eapp.env')\" == APP_TENANT=t-1 ]]"
check "the edge serves it again" "[[ \"\$(sh 'curl -sS --max-time 8 --cacert /tmp/pki/oca.pem --resolve e2eapp.example.com:443:127.0.0.1 --cert /tmp/pki/client.pem --key /tmp/pki/client.key https://e2eapp.example.com/version')\" == v1* ]]"
check "the data directory kept its content and its owner" "[[ \"\$(sh 'stat -c %u /srv/apps/e2eapp/migrated-v1')\" == 20000 ]]"
check "the app role in Postgres is still the app's own" "sh \"runuser -u postgres -- psql -Atc \\\"select pg_get_userbyid(datdba) from pg_database where datname='e2eapp'\\\" | grep -qx e2eapp\""
check "the socket directory is root-managed again (tmpfiles entry back)" "[[ \"\$(sh 'stat -c %U:%G:%a /run/apps/e2eapp; cat /etc/tmpfiles.d/union-e2eapp.conf | tail -1')\" == *'e2eapp:union-edge:2750'* ]]"
r=$(api rollback a) || true
print -- "rollback after the rebuild: $r"
check "the previous image was brought back too: a rollback works after a rebuild" "[[ '$r' == healthy* ]] && [[ \"\$(sh 'curl -s --unix-socket /run/apps/e2eapp/app.sock http://x/version')\" == v2* ]]"

# Resource classes. The far end of the connections is in the other network namespace, on an address apps are allowed to reach; the
# app's traffic goes there through the rootless network helper, as it would to the internet.
sh 'ip addr add 198.51.100.1/24 dev vh && ip -n peer addr add 198.51.100.2/24 dev vp
    systemd-run -q --unit=lsink ip netns exec peer /ops/bin/e2eapp sink 198.51.100.2:7000; sleep 1' > /dev/null
dial() { sh "curl -s --max-time 300 --unix-socket /run/apps/e2eapp/app.sock 'http://x/dial?net=$1&addr=198.51.100.2:7000&n=$2'" }
slice_prop() { sh "systemctl show -P $1 user-20000.slice" }
r=$(dial tcp 300) || true
print -- "web, 300 TCP connections: $r"
check "a web app can open 256 connections at once and no more, and those keep working" "[[ '$r' == 'opened=256 alive=256' ]]"
sleep 3
r=$(dial udp 300) || true
print -- "web, 300 UDP flows: $r"
udp=${${r#opened=}%% *}
check "UDP flows are capped too" "(( ${udp:-0} > 150 && ${udp:-999} <= 256 ))"
check "a web app's user slice has no CPU cap" "[[ \"\$(slice_prop CPUQuotaPerSecUSec)\" == infinity ]]"

r=$(api deploy a "$(body b1 '{"APP_STOP_DELAY":"40"}')") || true
print -- "batch deploy: $r"
check "a batch deployment is healthy" "[[ '$r' == healthy* ]]"
check "it gets the batch memory limit" "[[ \"\$(asuser e2eapp podman inspect --format '{{.HostConfig.Memory}}' union-e2eapp)\" == 1073741824 ]]"
check "root caps its user slice at one CPU, with a low weight" "[[ \"\$(slice_prop CPUQuotaPerSecUSec)\" == 1s && \"\$(slice_prop CPUWeight)\" == 50 ]]"
check "the kernel has the cap (cpu.max of the slice)" "[[ \"\$(sh 'cat /sys/fs/cgroup/user.slice/user-20000.slice/cpu.max')\" == '100000 100000' ]]"
check "the namespace user cannot lift it" "! asuser e2eapp systemctl set-property user-20000.slice CPUQuota=400%"
check "its processes are first in line when memory runs out" "[[ \"\$(sh 'cat /proc/\$(pgrep -n -u e2eapp -x app)/oom_score_adj')\" == 500 ]]"
check "it is in the firewall's batch set" "sh 'nft list set inet union batch_uids | grep -qw 20000'"
r=$(dial tcp 2100) || true
print -- "batch, 2100 TCP connections: $r"
check "a batch app can open 2000 connections at once and no more" "[[ '$r' == 'opened=2000 alive=2000' ]]"
check "reloading the firewall keeps the batch set" "sh 'nft -f /etc/nftables.conf && nft list set inet union batch_uids | grep -qw 20000'"
started=$EPOCHSECONDS
asuser e2eapp systemctl --user stop union-e2eapp.service > /dev/null 2>&1 || true
took=$(( EPOCHSECONDS - started ))
print -- "stop took ${took}s"
check "a stop waits for an app that needs 40 s (past the default 30)" "(( took >= 39 && took < 60 )) && sh 'test -e /srv/apps/e2eapp/stopped-cleanly'"
asuser e2eapp systemctl --user start union-e2eapp.service > /dev/null 2>&1 || true
sleep 2
started=$EPOCHSECONDS
r=$(api rollback a) || true
took=$(( EPOCHSECONDS - started ))
print -- "rollback to the web version: $r (${took}s)"
# At once: the version being replaced needs 40 s to stop, longer than the 30 s the one replacing it asks for.
check "rolling back to the web version is healthy, and it is the web version that answers" "[[ '$r' == healthy* && \"\$(sh 'curl -s --unix-socket /run/apps/e2eapp/app.sock http://x/version')\" == v2* ]]"
check "the version being replaced got its own stop timeout" "(( took >= 39 ))"
check "only one container is left" "[[ \"\$(asuser e2eapp podman ps --all --quiet | wc -l)\" == 1 ]]"
check "the CPU cap went with the class, in the kernel too" "[[ \"\$(sh 'cat /sys/fs/cgroup/user.slice/user-20000.slice/cpu.max')\" == 'max 100000' && \"\$(slice_prop CPUQuotaPerSecUSec)\" == infinity ]]"
check "so did the batch set membership" "! sh 'nft list set inet union batch_uids | grep -qw 20000' && ! sh 'test -e /etc/union/nft.d/20000.nft'"
sh 'systemctl stop lsink' > /dev/null || true

# This host's disk has no quotas (the limits themselves need a real ext4 mount, which a rootless container cannot make).
r=$(api deploy a "$(body s1)") || true
print -- "scratch deploy without quotas: $r"
check "an app asking for scratch space is refused where it cannot be limited" "[[ '$r' == failed* ]]"
check "and the running version is untouched" "[[ \"\$(sh 'curl -s --unix-socket /run/apps/e2eapp/app.sock http://x/version')\" == v2* ]]"

# ---- The federation signer: added to a host that already runs the deploy service (docs/WORKERS.md) -------------------------------
# The upgrade of a live host, and then what it promises: the key is the signer's alone, an app that asks gets a token it can read from
# inside its rootless container and nobody else can, and an app that stops asking loses it at once.
issuer=https://keys.example.net/union
sigenv=(-e UNION_SIGNER_ISSUER=$issuer -e UNION_DEPLOY_SHA256_SIGNER=$binsha[union-signer])
check "a signer issuer that is not https is refused" "! podman exec $depenv $sigenv -e UNION_SIGNER_ISSUER=http://keys.example.net/union $name bash /ops/bundle.sh > $tmp/g0.txt 2>&1 && grep -q UNION_SIGNER_ISSUER $tmp/g0.txt"
check "a signer issuer with a trailing slash is refused" "! podman exec $depenv $sigenv -e UNION_SIGNER_ISSUER=$issuer/ $name bash /ops/bundle.sh > $tmp/g1.txt 2>&1 && grep -q UNION_SIGNER_ISSUER $tmp/g1.txt"
check "a signer without its pinned sha256 is refused" "! podman exec $depenv -e UNION_SIGNER_ISSUER=$issuer $name bash /ops/bundle.sh > $tmp/g2.txt 2>&1 && grep -q 'union-signer' $tmp/g2.txt"
check "a signer binary that does not match its pinned sha256 is refused" "! podman exec $depenv $sigenv -e UNION_DEPLOY_SHA256_SIGNER=$(printf %064d 0) $name bash /ops/bundle.sh > $tmp/g3.txt 2>&1 && grep -q 'does not match its pinned' $tmp/g3.txt"
check "an issuer without the deploy service is refused" "! podman exec $sigenv $name bash /ops/bundle.sh > $tmp/g4.txt 2>&1 && grep -q 'needs the deploy service' $tmp/g4.txt"
depenv+=($sigenv)  # every converge from here on includes the signer
bundle_dep > $tmp/sig1.txt 2>&1 && rc=0 || rc=$?
if (( rc )); then tail -15 $tmp/sig1.txt >&2; fi
print -- "---- converge, adding the signer"; grep -E "^(changed|converge|FAIL)" $tmp/sig1.txt | cut -c1-160
check "converge adds the signer: the binary, a key made on the host, and the unit, and verify passes" "[[ $rc == 0 ]] && grep -q 'changed: /opt/union/bin/union-signer' $tmp/sig1.txt && grep -q 'changed: signing key created' $tmp/sig1.txt && grep -q 'changed: union-signer started' $tmp/sig1.txt && ! grep -q '^FAIL' $tmp/sig1.txt"
check "converge with the signer again changes nothing" "bundle_dep > $tmp/sig2.txt 2>&1 && grep -q 'converge: 0 change' $tmp/sig2.txt"
check "the signer runs as its own user, not root" "[[ \"\$(sh 'ps -o user:32= -C union-signer')\" == union-fed ]]"
check "systemd-analyze rates the signer's sandbox under 1.5" "sh 'systemd-analyze security union-signer.service --no-pager | tail -1' | tee $tmp/sigsec.txt | grep -qE 'exposure level for [^:]*: (0\\.[0-9]|1\\.[0-4]) '"
print -- "$(<$tmp/sigsec.txt)"
check "the signing key is the signer's alone: mode 400, unreadable to an app user" "[[ \"\$(sh 'stat -c %U:%G:%a /var/lib/union/signer/current.pem')\" == union-fed:union-fed:400 ]] && ! sh 'runuser -u s1app -- cat /var/lib/union/signer/current.pem'"
check "the signer's user is a system account, outside the app uid range" "[[ \"\$(sh 'id -u union-fed')\" -lt 1000 ]]"
sh 'runuser -u union-fed -- /opt/union/bin/union-signer jwks > /tmp/jwks.json 2> /tmp/jwks.err'
check "the key list the owner publishes holds one RS256 key and nothing private" "sh 'grep -q RS256 /tmp/jwks.json' && ! sh 'grep -qi private /tmp/jwks.json /tmp/jwks.err'"
check "the key was not created again by the second run" "[[ \"\$(sh 'ls /var/lib/union/signer | wc -l')\" == 1 ]]"

r=$(api deploy a "$(body z1 '{"APP_TENANT":"t-1"}')") || true
print -- "token-file deploy: $r"
if [[ $r != healthy* ]]; then
  print -- "---- the deployment's log"; api call a GET /v1/deployments/${r##* }/log | cut -c1-300 | tail -20
  print -- "---- the helper's journal"; sh 'journalctl -u union-deploy-helper --no-pager -n 40' | grep 'outcome=failed' | sed 's/.*detail=//' | cut -c1-900
fi
check "an app that asks for a token file deploys and is healthy" "[[ '$r' == healthy* ]]"
applist() { sh 'tr -d " \n" < /etc/union/azure/apps.json' }
check "it is on the signer's list under its namespace, the deploying identity" "[[ \"\$(applist)\" == '{\"version\":1,\"apps\":[{\"label\":\"e2eapp\",\"oid\":\"$oidA\"}]}' ]]"
check "its token directory belongs to the signer and carries the app's group" "[[ \"\$(sh 'stat -c %U:%G:%a /run/union-azure/e2eapp')\" == union-fed:e2eapp:2750 ]]"
for i in {1..40}; do if sh 'test -s /run/union-azure/e2eapp/token'; then break; fi; sleep 1; done
check "the signer wrote the token within a poll: the signer's file, the app's group, mode 640" "[[ \"\$(sh 'stat -c %U:%G:%a /run/union-azure/e2eapp/token')\" == union-fed:e2eapp:640 ]]"
r=$(sh 'curl -s --unix-socket /run/apps/e2eapp/app.sock http://x/azure')
print -- "the token as the app sees it: $r"
check "inside the rootless container the app reads it: subject is its namespace, issuer the published one, audience Entra's" "[[ '$r' == 'sub=union:$oidA iss=$issuer aud=api://AzureADTokenExchange write=denied' ]]"
check "the mount is read-only: the app cannot write beside its token" "[[ '$r' == *write=denied ]]"
check "another user on the host cannot read the token or list the directory" "! sh 'runuser -u s1other -- cat /run/union-azure/e2eapp/token' && ! sh 'runuser -u s1other -- ls /run/union-azure/e2eapp'"
check "the app's own user can read it" "sh 'runuser -u e2eapp -- cat /run/union-azure/e2eapp/token > /dev/null'"
check "the app's user cannot replace the token" "! sh 'runuser -u e2eapp -- sh -c \"echo x > /run/union-azure/e2eapp/token\"' && ! sh 'runuser -u e2eapp -- touch /run/union-azure/e2eapp/mine'"
sh 'rm -f /run/union-azure/e2eapp/token'
for i in {1..40}; do if sh 'test -s /run/union-azure/e2eapp/token'; then break; fi; sleep 1; done
check "a token that disappears is written again within a poll" "sh 'test -s /run/union-azure/e2eapp/token'"
sh 'journalctl -u union-signer --no-pager > /tmp/e2es.log'
check "the signer's journal audits the write by namespace" "sh 'grep -q \"audit=1 event=token-written ns=$oidA .* outcome=ok\" /tmp/e2es.log'"
check "and holds no token" "! sh 'grep -q eyJ /tmp/e2es.log'"
r=$(api deploy a "$(body v2)") || true
print -- "back to a version that does not ask: $r"
check "a version that stops asking is healthy" "[[ '$r' == healthy* ]]"
check "its token directory, and the token in it, are gone at once" "! sh 'test -e /run/union-azure/e2eapp' && ! sh 'test -e /etc/tmpfiles.d/union-e2eapp-azure.conf'"
check "it is off the signer's list" "[[ \"\$(applist)\" == '{\"version\":1,\"apps\":[]}' ]]"
check "the app no longer sees a token file" "[[ \"\$(sh 'curl -s --unix-socket /run/apps/e2eapp/app.sock http://x/azure')\" == 'no token file' ]]"

# Nothing secret in the logs: neither tokens nor the storage token.
sh 'journalctl -u union-deploy-api -u union-deploy-helper -u e2estub --no-pager > /tmp/e2ed.log'
check "the audit trail names the namespace, the step and the archive hash for the first deployment" "sh 'grep -q \"audit=1 event=step ns=$oidA job=.* step=switch sha256=${sha[v1]} outcome=ok\" /tmp/e2ed.log'"
check "a failed deployment step is audited as failed" "sh 'grep -q \"audit=1 event=step ns=$oidA .* step=migrate sha256=${sha[v1]} outcome=failed\" /tmp/e2ed.log'"
check "the reconcile pass is audited per step" "sh 'grep -q \"audit=1 event=reconcile ns=$oidA job=- step=edge sha256=${sha[v1]} outcome=ok\" /tmp/e2ed.log'"
check "converge recorded that its verification passed" "[[ \"\$(sh 'cut -d\" \" -f2 /var/lib/union/converge-verify')\" == ok ]]"
sh 'systemctl start union-healthd.service' > /dev/null || true
check "healthd reports the failure burst the forged tokens caused" "sh 'journalctl -u union-healthd --no-pager | grep -q \"deploy failures\"'"
# healthd's sandbox hides most of /home-like paths. A cap of 1 MiB, for one run, makes it report the store it measured: had it seen
# an empty /home, the store would be 0 and nothing would be logged.
sh 'mkdir -p /run/systemd/system/union-healthd.service.d && printf "[Service]\nExecStart=\nExecStart=/opt/union/bin/union-healthd -store-cap-mib=1\n" > /run/systemd/system/union-healthd.service.d/cap.conf && systemctl daemon-reload && systemctl start union-healthd.service' > /dev/null || true
check "healthd, in its sandbox, measures a namespace's image store" "sh 'journalctl -u union-healthd --no-pager | grep -q \"image store e2eapp.*of the cap\"'"
sh 'rm -r /run/systemd/system/union-healthd.service.d && systemctl daemon-reload' > /dev/null || true
check "a failure burst is a signal, not an outage: /healthz stays 200" "[[ \"\$(sh 'curl -s -o /dev/null -w %{http_code} --cacert /tmp/pki/oca.pem --resolve union.example.com:443:127.0.0.1 --cert /tmp/pki/client.pem --key /tmp/pki/client.key https://union.example.com/healthz')\" == 200 ]]"
check "no token and no storage credential in the harness log" "! sh 'for f in /var/lib/e2e/tok/a /var/lib/e2e/tok/b /var/lib/e2e/tok/forged_*; do grep -qF \"\$(cat \$f)\" /tmp/e2ed.log && exit 0; done; grep -q stub-storage-token /tmp/e2ed.log'"
check "the harness log recorded the auth refusals by reason" "sh 'grep -q \"event=auth-refused\" /tmp/e2ed.log'"
sh 'systemctl stop e2estub' > /dev/null || true

bundle_dep > $tmp/run4.txt 2>&1 && rc=0 || rc=$?
check "a second run after all this still changes nothing" "[[ $rc == 0 ]] && grep -q \"converge: 0 change\" $tmp/run4.txt"
if (( rc )) || ! grep -q "converge: 0 change" $tmp/run4.txt; then grep -E "changed|FAIL|converge" $tmp/run4.txt >&2; fi

# ---- The data disk --------------------------------------------------------------------------------------------------------------
# A rootless container cannot mount ext4: a plain file is formatted and inspected with the real tools, a tmpfs stands in for the
# filesystem, and the bind mounts, fstab entries and unit guards are real. Not proven here: a real block device and a reboot.
disk=/var/tmp/data.img
manager=user@$(sh 'id -u e2eapp').service  # the app's user manager
dd_env=(-e UNION_DATA_DEVICE=$disk -e UNION_TEST_DATA_TMPFS=1)
dd_run() { podman exec $depenv $dd_env "$@" $name bash /ops/bundle.sh }
paths='/var/lib/postgresql /var/lib/union /srv/apps /srv/scratch /etc/union/tls'
mounted_all="for p in $paths; do mountpoint -q \$p || exit 1; done"
none_mounted="for p in $paths; do mountpoint -q \$p && exit 1; done; true"
row() { sh 'runuser -u e2eapp -- psql -At -h /var/run/postgresql -d e2eapp -c "select string_agg(x::text, \$\$,\$\$ order by x) from keepme"' }
served() { sh 'curl -s --unix-socket /run/apps/e2eapp/app.sock http://x/version' }

sh "truncate -s 64M $disk && mkfs.ext4 -q -L other $disk" > /dev/null
before=$(sh "sha256sum $disk")
check "a disk with someone else's filesystem is refused, even with init" "! dd_run -e UNION_DATA_INIT=1 > $tmp/dd0.txt 2>&1 && grep -q 'refusing to touch' $tmp/dd0.txt"
check "the refused disk is byte for byte unchanged" "[[ \"\$(sh 'sha256sum $disk')\" == '$before' ]] && sh '$none_mounted'"

sh "rm $disk && truncate -s 64M $disk" > /dev/null
check "a blank disk without init is left alone and verify says so" "! dd_run > $tmp/dd1.txt 2>&1 && grep -q 'blank and unused' $tmp/dd1.txt && grep -q 'FAIL: /var/lib/postgresql is on the data disk' $tmp/dd1.txt && ! sh 'blkid -p $disk' && sh '$none_mounted'"
check "the host keeps running meanwhile" "sh 'systemctl is-active --quiet postgresql union-deploy-helper'"

version_before=$(served) row_before=$(row)
key_before=$(sh 'sha256sum < /etc/union/tls/origin.key')
dd_run -e UNION_DATA_INIT=1 > $tmp/dd2.txt 2>&1 && rc=0 || rc=$?
if (( rc )); then tail -20 $tmp/dd2.txt >&2; fi
check "init formats the blank disk, moves the data and passes verify" "[[ $rc == 0 ]] && grep -q 'formatted the blank data disk' $tmp/dd2.txt && ! grep -q FAIL $tmp/dd2.txt && sh '$mounted_all'"
check "the database content is there" "[[ -n '$row_before' && \"\$(row)\" == '$row_before' ]]"
features="dumpe2fs -h $disk 2>/dev/null | grep '^Filesystem features:' | grep -qw project"
check "the new filesystem can limit a directory" "sh \"$features\""
sleep 5
check "the app serves the same version again" "[[ -n '$version_before' && \"\$(served)\" == '$version_before' ]]"
check "ownership and the origin key survived" "[[ \"\$(sh 'stat -c %u /srv/apps/e2eapp/migrated-v1')\" == 20000 && \"\$(sh 'sha256sum < /etc/union/tls/origin.key')\" == '$key_before' ]]"
check "the originals are still on the OS disk, beneath the mounts" "sh 'mkdir -p /mnt/under && mount --bind / /mnt/under && test -s /mnt/under/etc/union/tls/origin.key && test -e /mnt/under/srv/apps/e2eapp/migrated-v1; rc=\$?; umount /mnt/under; exit \$rc'"
check "a second run changes nothing, with or without init" "dd_run > $tmp/dd3.txt 2>&1 && grep -q 'converge: 0 change' $tmp/dd3.txt && dd_run -e UNION_DATA_INIT=1 > $tmp/dd4.txt 2>&1 && grep -q 'converge: 0 change' $tmp/dd4.txt"

# Dropped mounts come back with the services that need them. With no way to mount, nothing that writes may start. A rerun then adopts
# the disk without copying over it.
sh 'runuser -u e2eapp -- psql -q -h /var/run/postgresql -d e2eapp -c "insert into keepme values (43)"' > /dev/null
row_after=$(row)
# The sleep lets systemd notice the unmounts: it reads the mount table asynchronously.
unmount_all="systemctl stop union-healthd.timer union-backup.timer union-deploy-api union-deploy-helper union-signer $manager 'postgresql@*' postgresql nginx
    for p in $paths; do umount \$p || exit 1; done; sleep 3"
start_all="systemctl start postgresql union-deploy-helper union-signer nginx $manager; sleep 5"
sh "$unmount_all" > /dev/null
sh "$start_all" > /dev/null 2>&1 || true
check "dropped mounts come back when the services start" "sh '$mounted_all' && sh 'runuser -u postgres -- pg_isready -q' && sh 'systemctl is-active --quiet nginx union-deploy-helper'"

sh "$unmount_all
    sed -i '/^# union-data begin\$/,/^# union-data end\$/d' /etc/fstab; systemctl daemon-reload" > /dev/null
sh "$start_all" > /dev/null 2>&1 || true
check "without the mounts Postgres does not start" "! sh 'runuser -u postgres -- pg_isready -q'"
check "without the mounts the helper does not start" "! sh 'systemctl is-active --quiet union-deploy-helper'"
check "without the mounts nginx does not start" "! sh 'systemctl is-active --quiet nginx'"
check "without the mounts the app unit does not start" "! asuser e2eapp systemctl --user is-active union-e2eapp.service"
check "verify fails without the mounts" "! dd_run verify > $tmp/dd5.txt 2>&1"
sh "systemctl stop $manager" > /dev/null
dd_run > $tmp/dd6.txt 2>&1 && rc=0 || rc=$?
if (( rc )); then tail -20 $tmp/dd6.txt >&2; fi
check "a rerun without init adopts the disk and copies nothing" "[[ $rc == 0 ]] && ! grep -q 'copied ' $tmp/dd6.txt && sh '$mounted_all'"
check "what was written after the move is still there" "[[ '$row_after' == *43* && \"\$(row)\" == '$row_after' ]]"
check "the edge runs again" "sh 'systemctl is-active --quiet nginx'"
# A disk set up by an earlier release: no scratch directory and no quota features. This is the upgrade of a live host.
# The fstab entry and the unit guard go too, or systemd makes the directory again.
sh "systemctl stop union-healthd.timer union-backup.timer union-deploy-api union-deploy-helper union-signer $manager 'postgresql@*' postgresql nginx
    umount /srv/scratch && sed -i '\\| /srv/scratch |d' /etc/fstab
    sed -i 's| /srv/scratch||; /=\\/srv\\/scratch\$/d' /etc/systemd/system/union-deploy-helper.service.d/union-data.conf
    systemctl daemon-reload; rmdir /var/lib/union-data/scratch && tune2fs -Q ^prjquota -O ^project $disk > /dev/null
    systemctl start postgresql union-deploy-helper union-deploy-api union-signer nginx $manager union-healthd.timer union-backup.timer; sleep 5" > /dev/null
check "the old-style disk is what the upgrade starts from" "! sh \"$features\" && ! sh 'test -d /var/lib/union-data/scratch'"
dd_run > $tmp/q1.txt 2>&1 && rc=0 || rc=$?
if (( rc )); then tail -20 $tmp/q1.txt >&2; fi
check "converge adds the scratch directory and says quotas are off, without turning them on unasked" "[[ $rc == 0 ]] && grep -q 'disk quotas are off' $tmp/q1.txt && grep -q 'changed: /srv/scratch is on the data disk' $tmp/q1.txt && ! sh \"$features\" && sh '$mounted_all'"
dd_run -e UNION_DATA_QUOTA=1 > $tmp/q2.txt 2>&1 && rc=0 || rc=$?
if (( rc )); then tail -20 $tmp/q2.txt >&2; fi
check "asked once, it turns quotas on and passes verify" "[[ $rc == 0 ]] && grep -q 'disk quotas turned on' $tmp/q2.txt && ! grep -q FAIL $tmp/q2.txt && sh \"$features\" && sh '$mounted_all'"
sleep 5
check "the database, the app and the edge are back" "[[ \"\$(row)\" == '$row_after' && -n \"\$(served)\" ]] && sh 'systemctl is-active --quiet nginx union-deploy-helper union-deploy-api union-healthd.timer'"
check "asking again changes nothing" "dd_run -e UNION_DATA_QUOTA=1 > $tmp/q3.txt 2>&1 && grep -q 'converge: 0 change' $tmp/q3.txt"
check "a host that expects its disk refuses to run without one" "! dd_run -e UNION_DATA_DEVICE=none > $tmp/dd7.txt 2>&1 && grep -q 'expects a data disk' $tmp/dd7.txt"

print -- ${${fail:#0}:+"SOME CHECKS FAILED"}
exit $fail
