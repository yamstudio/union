#!/usr/bin/env bash
# shellcheck disable=SC2016  # the verify steps pass single-quoted scripts to bash -c on purpose
# union converge: idempotent desired state for the host. Run as root on a bare Debian stable VM (arm64 or amd64).
# Modes: apply (default: converge, then verify), verify (check only), print-edge-config (print the edge config apply would install).
# Bash, not zsh: it runs on a bare VM. Everything it installs is generic; it never touches app namespaces (the deploy helper owns those).
# Environment (all optional; test overrides are marked):
#   UNION_EDGE_LABEL_DOMAIN  public wildcard domain, example.com form (default: example.com)
#   UNION_REBOOT_WINDOW      HH:MM, local time, for the automatic reboot (default 03:30)
#   UNION_ORIGIN_CERT_FILE / UNION_CLIENT_CA_FILE  local PEM files (otherwise read from UNION_EDGE_BLOB_URL)
#   UNION_EDGE_BLOB_URL      https URL of the platform storage prefix holding origin.pem and client-ca.pem (read with the host identity)
#   UNION_PATCH              apply | dry-run (default apply; dry-run skips the package upgrade, test only)
#   UNION_DATA_DEVICE        the data disk (default: the Azure LUN 0 link when it exists; "none" for a host without one)
#   UNION_DATA_INIT          1 once, to format a BLANK data disk and copy the host's data onto it (services stop meanwhile)
#   UNION_DATA_QUOTA         1 once, to turn on disk limits on a data disk set up without them (services stop meanwhile)
#   UNION_TEST_DATA_TMPFS    1: the data device is a plain file and a tmpfs stands in for its filesystem (test only)
#   Deploy service (all of the first four enable it; none is a secret, and none is ever committed):
#   UNION_DEPLOY_TENANT, UNION_DEPLOY_AUDIENCE_URI, UNION_DEPLOY_AUDIENCE_ID, UNION_IMAGES_URL (https URL of the images container)
#   UNION_DEPLOY_SHA256_API / _HELPER / _HEALTHD   expected sha256 of each binary (required when enabled; checked before install)
#   UNION_DEPLOY_BIN_DIR     local directory holding the three binaries (otherwise read from UNION_EDGE_BLOB_URL/bin/)
#   UNION_LOGIN_URL, UNION_IDENTITY_ENDPOINT        optional overrides (identity endpoint: loopback or link-local only; test)
#   Federation signer (optional; needs the deploy service; both are required together, neither is a secret):
#   UNION_SIGNER_ISSUER      https URL where the owner publishes the signer's public key, without a trailing slash; it is in every app's
#                            federated credential, so it cannot change once apps trust it
#   UNION_DEPLOY_SHA256_SIGNER   expected sha256 of the union-signer binary
set -euo pipefail
umask 022
export DEBIAN_FRONTEND=noninteractive

mode=${1:-apply}
changes=0
fails=0

log()     { printf '%s\n' "$*"; }
changed() { changes=$((changes + 1)); log "changed: $*"; }
die()     { printf 'converge: %s\n' "$*" >&2; exit 1; }
pass()    { log "ok: $*"; }
fail()    { fails=$((fails + 1)); log "FAIL: $*"; }

# --- inputs, validated before anything changes -------------------------------------------------------------------------------
domain=${UNION_EDGE_LABEL_DOMAIN:-example.com}
tls=/etc/union/tls
window=${UNION_REBOOT_WINDOW:-03:30}
patch=${UNION_PATCH:-apply}
[[ $domain =~ ^([a-z0-9]([a-z0-9-]*[a-z0-9])?\.)+[a-z]{2,}$ ]] || die "UNION_EDGE_LABEL_DOMAIN is not a plain domain name"
[[ $window =~ ^([01][0-9]|2[0-3]):[0-5][0-9]$ ]]             || die "UNION_REBOOT_WINDOW must be HH:MM"
[[ $patch == apply || $patch == dry-run ]]                    || die "UNION_PATCH must be apply or dry-run"
origin_file=${UNION_ORIGIN_CERT_FILE:-}
ca_file=${UNION_CLIENT_CA_FILE:-}
blob_url=${UNION_EDGE_BLOB_URL:-}
if [[ -n $blob_url ]]; then
  [[ $blob_url =~ ^https://[a-z0-9.-]+(/[A-Za-z0-9._/-]*)?$ || ( ${UNION_TEST_ALLOW_HTTP:-} == 1 && $blob_url =~ ^http://[a-z0-9.:-]+(/[A-Za-z0-9._/-]*)?$ ) ]] \
    || die "UNION_EDGE_BLOB_URL must be an https URL"
fi
dep_tenant=${UNION_DEPLOY_TENANT:-}; dep_aud_uri=${UNION_DEPLOY_AUDIENCE_URI:-}; dep_aud_id=${UNION_DEPLOY_AUDIENCE_ID:-}; images_url=${UNION_IMAGES_URL:-}
backups_url=${UNION_BACKUPS_URL:-}
signer_issuer=${UNION_SIGNER_ISSUER:-}
signer_enabled=0
login_url=${UNION_LOGIN_URL:-}; imds_ep=${UNION_IDENTITY_ENDPOINT:-}; bin_dir=${UNION_DEPLOY_BIN_DIR:-}
deploy_enabled=0
if [[ -n $dep_tenant$dep_aud_uri$dep_aud_id$images_url ]]; then
  guid='^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$'
  [[ $dep_tenant =~ $guid && $dep_aud_id =~ $guid ]]                       || die "UNION_DEPLOY_TENANT and UNION_DEPLOY_AUDIENCE_ID must be GUIDs"
  [[ $dep_aud_uri =~ ^api://[A-Za-z0-9._-]{1,128}$ ]]                       || die "UNION_DEPLOY_AUDIENCE_URI must be api://<name>"
  [[ $images_url =~ ^https://[a-z0-9.-]+(:[0-9]{1,5})?(/[A-Za-z0-9._~/-]*[A-Za-z0-9._~-])?$ ]] || die "UNION_IMAGES_URL must be an https URL without a trailing slash"
  [[ -z $backups_url || $backups_url =~ ^https://[a-z0-9.-]+(:[0-9]{1,5})?(/[A-Za-z0-9._~/-]*[A-Za-z0-9._~-])?$ ]] || die "UNION_BACKUPS_URL must be an https URL without a trailing slash"
  [[ -z $login_url || $login_url =~ ^https://[a-z0-9.-]+(:[0-9]{1,5})?$ ]] || die "UNION_LOGIN_URL must be an https origin"
  [[ -z $imds_ep || $imds_ep =~ ^http://(169\.254\.169\.254|127\.0\.0\.1:[0-9]{1,5})(/[a-z0-9/_-]*)?$ ]] || die "UNION_IDENTITY_ENDPOINT must be loopback or link-local"
  [[ -z $bin_dir || $bin_dir =~ ^/[A-Za-z0-9._/-]+$ ]]                      || die "UNION_DEPLOY_BIN_DIR must be an absolute path"
  declare -A dep_sha=([union-deploy-api]=${UNION_DEPLOY_SHA256_API:-} [union-deploy-helper]=${UNION_DEPLOY_SHA256_HELPER:-} [union-healthd]=${UNION_DEPLOY_SHA256_HEALTHD:-})
  if [[ -n $signer_issuer ]]; then
    [[ $signer_issuer =~ ^https://[a-z0-9.-]+(:[0-9]{1,5})?(/[A-Za-z0-9._~/-]*[A-Za-z0-9._~-])?$ && $signer_issuer != *..* ]] \
      || die "UNION_SIGNER_ISSUER must be an https URL without a trailing slash"
    dep_sha[union-signer]=${UNION_DEPLOY_SHA256_SIGNER:-}
    signer_enabled=1
  fi
  for b in "${!dep_sha[@]}"; do
    [[ ${dep_sha[$b]} =~ ^[0-9a-f]{64}$ ]] || die "a sha256 for $b is required (UNION_DEPLOY_SHA256_*)"
  done
  deploy_enabled=1
elif [[ -n $signer_issuer ]]; then
  die "UNION_SIGNER_ISSUER needs the deploy service (UNION_DEPLOY_* and UNION_IMAGES_URL)"
fi
data_dev=${UNION_DATA_DEVICE:-}
data_init=${UNION_DATA_INIT:-0}
data_test=${UNION_TEST_DATA_TMPFS:-0}
data_quota=${UNION_DATA_QUOTA:-0}
data_default=/dev/disk/azure/data/by-lun/0
if [[ -z $data_dev && -e $data_default ]]; then data_dev=$data_default; fi
[[ -z $data_dev || $data_dev == none || $data_dev =~ ^/[A-Za-z0-9._/-]+$ ]] || die "UNION_DATA_DEVICE must be an absolute path or none"
[[ $data_init == 0 || $data_init == 1 ]] || die "UNION_DATA_INIT must be 0 or 1"
[[ $data_quota == 0 || $data_quota == 1 ]] || die "UNION_DATA_QUOTA must be 0 or 1"
if [[ $data_dev == none ]]; then data_dev=; fi
case $mode in apply | verify | print-edge-config) ;; *) die "usage: converge.sh [apply|verify|print-edge-config]" ;; esac

# --- desired state -----------------------------------------------------------------------------------------------------------
# The link-local metadata address, link-local, RFC 1918, CGNAT and loopback are denied to app uids (apps need only the internet).
# Apps are unix users in the range below; the deploy helper creates them. Egress to loopback is denied except the edge reaches apps
# over unix sockets, so no loopback exception is needed.
APP_UID_MIN=20000
APP_UID_MAX=29999
WIRE_SERVER=168.63.129.16   # Azure platform address: DNS, guest agent. The metadata address is in the denied set (link-local).
METADATA=169.254.169.254    # Azure instance metadata, including the managed identity's token endpoint.
# Connections one app may have open at once, outgoing, by class (the deploy helper puts batch apps in the batch_uids set).
WEB_CONNECTIONS=256
BATCH_CONNECTIONS=2000
nft_members=/etc/union/nft.d   # written by the deploy helper, included by the rules so a reload and a reboot keep them
POSTGRES_MEMORY=256M           # memory the kernel reclaims from others before it takes it from Postgres
PACKAGES=(nftables nginx openssl postgresql unattended-upgrades podman uidmap passt dbus-user-session ca-certificates curl e2fsprogs quota)

nft_rules() {
  cat <<NFT
# managed by union converge; do not edit
table inet union
delete table inet union
table inet union {
  set denied_v4 {
    type ipv4_addr; flags interval
    elements = { 0.0.0.0/8, 10.0.0.0/8, 100.64.0.0/10, 127.0.0.0/8, 169.254.0.0/16, 172.16.0.0/12, 192.168.0.0/16 }
  }
  set denied_v6 {
    type ipv6_addr; flags interval
    elements = { ::1/128, fc00::/7, fe80::/10 }
  }
  set batch_uids {
    type uid
  }
  set web_connections {
    type uid; size 65535; flags dynamic
  }
  set batch_connections {
    type uid; size 65535; flags dynamic
  }
  chain input {
    type filter hook input priority 0; policy drop;
    iifname "lo" accept
    ct state established,related accept
    ct state invalid drop
    meta l4proto { icmp, ipv6-icmp } accept
    udp sport 67 udp dport 68 accept
    tcp dport 443 accept
  }
  chain forward {
    type filter hook forward priority 0; policy drop;
  }
  chain output {
    type filter hook output priority 0; policy accept;
    # A cap on each app's open connections (a UDP flow counts until it has been idle a while). All of an app's traffic leaves under
    # its own uid. Over the cap a new connection is refused and the open ones carry on. First, so nothing below accepts past it.
    meta skuid >= $APP_UID_MIN meta skuid <= $APP_UID_MAX meta skuid != @batch_uids ct state new add @web_connections { meta skuid ct count over $WEB_CONNECTIONS } counter reject
    meta skuid @batch_uids ct state new add @batch_connections { meta skuid ct count over $BATCH_CONNECTIONS } counter reject
    # Apps may use the platform resolver (it lives on the wire-server address) and nothing else there: the wire server also serves
    # extension and run-command settings.
    meta skuid >= $APP_UID_MIN meta skuid <= $APP_UID_MAX ip daddr $WIRE_SERVER udp dport 53 accept
    meta skuid >= $APP_UID_MIN meta skuid <= $APP_UID_MAX ip daddr $WIRE_SERVER tcp dport 53 accept
    meta skuid >= $APP_UID_MIN meta skuid <= $APP_UID_MAX ip daddr $WIRE_SERVER counter drop
    meta skuid >= $APP_UID_MIN meta skuid <= $APP_UID_MAX ip daddr @denied_v4 counter drop
    meta skuid >= $APP_UID_MIN meta skuid <= $APP_UID_MAX ip6 daddr @denied_v6 counter drop
    # The instance metadata service hands out the host identity's tokens: root's alone (converge, the helper, the platform agent).
    meta skuid != 0 ip daddr $METADATA counter drop
  }
}
include "$nft_members/*.nft"
NFT
}

deploy_server() {
  # Platform host. Without the deploy service only the generic health answer exists; with it, /healthz and /v1/ go to the parser on
  # loopback (small bodies only) and anything else is closed.
  if ((deploy_enabled)); then
    cat <<DEP
	# Platform host: the deploy parser on loopback.
	server {
		listen 443 ssl;
		server_name union.${domain};
		if (\$ssl_client_verify != SUCCESS) { return 444; }
		client_max_body_size 32k;
		location = /healthz { proxy_pass http://127.0.0.1:8480; proxy_set_header Host \$host; }
		location /v1/ { proxy_pass http://127.0.0.1:8480; proxy_set_header Host \$host; proxy_read_timeout 30s; }
		location / { return 444; }
	}
DEP
  else
    cat <<DEP
	# Platform host: the generic health answer (the deploy service is not enabled).
	server {
		listen 443 ssl;
		server_name union.${domain};
		if (\$ssl_client_verify != SUCCESS) { return 444; }
		location = /healthz { return 200; }
		location / { return 444; }
	}
DEP
  fi
}

edge_config() {
  # The edge: nginx from the distro (security updates arrive unattended). It serves only connections that present the per-zone client
  # certificate (authenticated origin pulls); everything else, and every unknown host, is closed without a response. Per-label blocks
  # are generated by the deploy helper into /etc/union/edge.d from the label table, never from caller text.
  cat <<EDGE
# managed by union converge
user union-edge;
worker_processes auto;
pid /run/nginx.pid;
error_log /var/log/nginx/error.log warn;
events { worker_connections 512; }
http {
	server_tokens off;
	access_log off;
	client_max_body_size 8m;
	client_header_timeout 10s;
	client_body_timeout 30s;
	send_timeout 30s;
	keepalive_timeout 30s;
	ssl_certificate $tls/origin.crt;
	ssl_certificate_key $tls/origin.key;
	ssl_client_certificate $tls/client-ca.pem;
	ssl_verify_client optional;
	ssl_protocols TLSv1.2 TLSv1.3;
	ssl_session_tickets off;
	add_header X-Content-Type-Options nosniff always;
	add_header Strict-Transport-Security "max-age=31536000" always;

	# The client address an app may trust. Every request arrives through the proxying CDN (the client certificate is required), which
	# appends the address it saw to X-Forwarded-For; whatever the client sent comes before that, so only the LAST entry is trustworthy.
	# Apps get it as X-Real-IP and as the whole of X-Forwarded-For (a client-supplied chain is never passed on).
	map \$http_x_forwarded_for \$union_client_ip {
		default \$remote_addr;
		"~(?<last>[0-9a-fA-F.:]+)\s*\$" \$last;
	}

	# Unknown host: close the connection.
	server {
		listen 443 ssl default_server;
		server_name _;
		return 444;
	}
$(deploy_server)
	include /etc/union/edge.d/*.conf;
}
EDGE
}

if [[ $mode == print-edge-config ]]; then edge_config; exit 0; fi

kernel_memory_low() { # kernel_memory_low <unit>: the protection its cgroup really has, in bytes
  local group
  group=$(systemctl show -P ControlGroup "$1")
  [[ -n $group ]] && cat "/sys/fs/cgroup$group/memory.low" 2>/dev/null
}

# --- helpers: write a file only when its content changes ---------------------------------------------------------------------
wrote=0   # set to 1 by write_file when it replaced a file; callers reset it before a group of files
write_file() { # write_file <path> <mode> <owner:group>   (content on stdin)
  local path=$1 perm=$2 own=$3 tmp
  tmp=$(mktemp "${path}.XXXXXX")
  cat >"$tmp"
  chown "$own" "$tmp"; chmod "$perm" "$tmp"
  if [[ -f $path ]] && cmp -s "$tmp" "$path" && [[ $(stat -c '%a %U:%G' "$path") == "${perm#0} $own" ]]; then
    rm -f "$tmp"; return 0
  fi
  mv -f "$tmp" "$path"
  wrote=1
  changed "$path"
}

# --- the data disk: everything that must outlive the OS disk -----------------------------------------------------------------
# The disk is mounted at data_mnt and each directory below is bind-mounted from it over its usual path. Guard drop-ins keep every
# service that writes there from starting unless the path is a mount point, so nothing is ever written to the OS disk by mistake.
data_mnt=/var/lib/union-data
data_flag=/etc/union/data-disk              # on the OS disk: this host expects its data disk
data_ready=$data_mnt/.union-data-ready      # on the data disk: it holds a complete copy and is the source of truth
data_label=union-data
data_map=(/var/lib/postgresql:postgresql /var/lib/union:union /srv/apps:apps /srv/scratch:scratch "$tls:tls")

data_disk_state() { # absent | blank | ours | foreign
  local out rc=0
  if [[ ! -e $data_dev ]]; then echo absent; return; fi
  if [[ ! -b $data_dev && ! ($data_test == 1 && -f $data_dev) ]]; then echo foreign; return; fi
  out=$(blkid -p -o export "$data_dev" 2>/dev/null) || rc=$?
  if ((rc == 2)) && [[ -z $out ]]; then
    # no signature at all; a real disk must also have no partitions or holders
    if [[ -b $data_dev && $(lsblk -nro NAME "$data_dev" | wc -l) != 1 ]]; then echo foreign; else echo blank; fi
  elif ((rc == 0)) && grep -qx 'TYPE=ext4' <<<"$out" && grep -qx "LABEL=$data_label" <<<"$out"; then
    echo ours
  else
    echo foreign
  fi
}

has_project_quota() { # the data disk's filesystem can limit a directory
  local features
  features=$(dumpe2fs -h "$data_dev" 2>/dev/null | grep '^Filesystem features:') || return 1
  [[ " $features " == *" project "* ]]
}

data_mount() { # mount the data disk (the tmpfs stand-in in the test)
  if mountpoint -q "$data_mnt"; then return 0; fi
  if [[ $data_test == 1 ]]; then
    mount -t tmpfs union-test "$data_mnt"
  elif has_project_quota; then
    mount -o prjquota "$data_dev" "$data_mnt"
  else
    mount "$data_dev" "$data_mnt"
  fi
}

data_bind_all() {
  local m src name
  for m in "${data_map[@]}"; do
    src=${m%:*}; name=${m##*:}
    if ! data_bound "$src" "$name"; then mount --bind "$data_mnt/$name" "$src"; changed "$src is on the data disk"; fi
  done
}

data_bound() { # data_bound <path> <name>: the path is a mount of that directory of the data disk
  mountpoint -q "$data_mnt" && mountpoint -q "$1" && [[ $(stat -c '%d:%i' "$1") == "$(stat -c '%d:%i' "$data_mnt/$2")" ]]
}

data_in_use() {
  local m
  for m in "${data_map[@]}"; do data_bound "${m%:*}" "${m##*:}" || return 1; done
}

data_guard() { # data_guard <drop-in directory> <path...>
  local dir=$1 p; shift
  install -d -m 0755 -o root -g root "$dir"
  write_file "$dir/union-data.conf" 0644 root:root < <(
    printf '# managed by union converge\n[Unit]\nRequiresMountsFor=%s\n' "$*"
    for p in "$@"; do printf 'ConditionPathIsMountPoint=%s\n' "$p"; done
  )
}

data_guards() {
  local sys=/etc/systemd/system
  wrote=0
  write_file "$data_flag" 0644 root:root <<<"$data_dev"
  data_guard "$sys/postgresql@.service.d" /var/lib/postgresql
  data_guard "$sys/nginx.service.d" "$tls"
  data_guard "$sys/union-deploy-helper.service.d" /var/lib/union /srv/apps /srv/scratch /var/lib/postgresql
  data_guard "$sys/union-deploy-api.service.d" /var/lib/union
  data_guard "$sys/union-signer.service.d" /var/lib/union
  data_guard "$sys/union-healthd.service.d" /var/lib/union
  data_guard "$sys/union-backup.service.d" /var/lib/union /var/lib/postgresql
  # App units are user units named union-<label>; their managers may not require system mounts, so they only check.
  install -d -m 0755 -o root -g root /etc/systemd/user/union-.service.d
  write_file /etc/systemd/user/union-.service.d/union-data.conf 0644 root:root <<'UNIT'
# managed by union converge
[Unit]
ConditionPathIsMountPoint=/srv/apps
UNIT
  # nofail mounts are not ordered before boot targets, so the user managers wait for them here (ordering only).
  install -d -m 0755 -o root -g root "$sys/user@.service.d"
  write_file "$sys/user@.service.d/union-data.conf" 0644 root:root <<'UNIT'
# managed by union converge
[Unit]
After=srv-apps.mount srv-scratch.mount var-lib-postgresql.mount
UNIT
  if ((wrote)); then systemctl daemon-reload; fi
}

data_fstab() {
  local source m
  if [[ $data_test == 1 ]]; then
    source="union-test $data_mnt tmpfs nofail 0 0"
  else
    local options=defaults,nofail,discard,x-systemd.device-timeout=30s
    if has_project_quota; then options+=,prjquota; fi
    source="UUID=$(blkid -p -s UUID -o value "$data_dev") $data_mnt ext4 $options 0 2"
  fi
  wrote=0
  write_file /etc/fstab 0644 root:root < <(
    if [[ -f /etc/fstab ]]; then sed '/^# union-data begin$/,/^# union-data end$/d' /etc/fstab; fi
    printf '# union-data begin\n%s\n' "$source"
    for m in "${data_map[@]}"; do
      printf '%s %s none bind,nofail,x-systemd.requires-mounts-for=%s 0 0\n' "$data_mnt/${m##*:}" "${m%:*}" "$data_mnt"
    done
    printf '# union-data end\n'
  )
  if ((wrote)); then systemctl daemon-reload; fi
}

data_app_uids() { # the namespace uids this host knows
  local f
  for f in /var/lib/union/uids/*; do
    if [[ -f $f ]]; then cat "$f"; fi
  done
}

data_stop_writers() {
  local u uid
  for u in union-healthd.timer union-backup.timer union-healthd.service union-backup.service union-deploy-api.service union-deploy-helper.service union-signer.service; do
    if systemctl is-active --quiet "$u"; then systemctl stop "$u"; fi
  done
  for uid in $(data_app_uids); do systemctl stop "user@$uid.service"; done
  systemctl stop 'postgresql@*.service' postgresql.service
  for _ in $(seq 1 30); do
    runuser -u postgres -- pg_isready -q || return 0
    sleep 1
  done
  die "postgresql did not stop"
}

data_start_writers() {
  local u uid
  systemctl start postgresql.service
  for uid in $(data_app_uids); do
    if getent passwd "$uid" >/dev/null; then systemctl start "user@$uid.service"; fi
  done
  for u in union-deploy-helper.service union-deploy-api.service union-signer.service union-healthd.timer union-backup.timer; do
    if systemctl is-enabled --quiet "$u" 2>/dev/null; then systemctl start "$u"; fi
  done
}

data_listing() { (cd "$1" && find . -printf '%P|%y|%U|%G|%m|%l\n' | LC_ALL=C sort); }

data_copy() { # the disk holds nothing of value yet: no ready marker
  local m src dst
  for m in "${data_map[@]}"; do
    src=${m%:*}; dst=$data_mnt/${m##*:}
    ! mountpoint -q "$src" || die "$src is already a mount point; refusing to copy from it"
    rm -rf --one-file-system "$dst"
    cp -a "$src" "$dst"
    diff -r --no-dereference -q "$src" "$dst" >/dev/null || die "the copy of $src differs in content"
    [[ $(data_listing "$src") == "$(data_listing "$dst")" ]] || die "the copy of $src differs in ownership or mode"
    changed "copied $src to the data disk"
  done
  sync
  date -u +%FT%TZ >"$data_ready"
  sync
}

# Turning project quotas on rewrites filesystem metadata, so the disk must be unmounted: everything that uses it stops, and starts again
# whether or not it worked.
data_enable_quota() {
  local m ok=1 rc=0 edge=0
  [[ $data_quota == 1 ]] || return 0
  if has_project_quota; then return 0; fi
  if systemctl is-active --quiet nginx; then edge=1; systemctl stop nginx; fi
  data_stop_writers
  sleep 3   # systemd notices unmounts asynchronously
  for m in "${data_map[@]}"; do
    if mountpoint -q "${m%:*}" && ! umount "${m%:*}"; then ok=0; fi
  done
  if ((ok)) && [[ $data_test != 1 ]]; then umount "$data_mnt" || ok=0; fi
  if ((ok)); then
    e2fsck -f -p "$data_dev" >/dev/null || rc=$?   # 1 means it repaired something
    if ((rc > 1)) || ! tune2fs -O project -Q prjquota "$data_dev" >/dev/null; then ok=0; fi
  fi
  data_mount
  data_bind_all
  data_fstab
  data_start_writers
  if ((edge)); then systemctl start nginx; fi
  ((ok)) || die "could not turn on disk quotas; the data disk is mounted again, unchanged"
  changed "disk quotas turned on"
}

data_disk() {
  local state m
  if [[ -z $data_dev ]]; then
    [[ ! -f $data_flag ]] || die "this host expects a data disk, but none is configured or present"
    return 0
  fi
  install -d -m 0700 -o root -g root "$tls"
  if data_in_use; then data_guards; data_fstab; data_enable_quota; return 0; fi
  state=$(data_disk_state)
  case $state in
    absent)  die "the data disk $data_dev is not there" ;;
    foreign) die "refusing to touch $data_dev: it is neither blank nor a union data disk" ;;
    blank)
      if [[ $data_init != 1 ]]; then
        [[ ! -f $data_flag ]] || die "this host expects its data, but the disk is blank"
        log "info: the data disk is blank and unused (run once with UNION_DATA_INIT=1)"
        return 0
      fi
      mkfs.ext4 -q -O quota,project -E quotatype=prjquota -L "$data_label" "$data_dev"
      changed "formatted the blank data disk" ;;
  esac
  install -d -m 0755 -o root -g root "$data_mnt"
  data_mount
  [[ -f $data_ready || $data_init == 1 ]] || die "the data disk holds no complete copy (an interrupted run?): run once with UNION_DATA_INIT=1"

  data_guards          # first: from here on nothing starts on the OS disk's copy, even if this run is interrupted
  data_stop_writers
  if [[ -f $data_ready ]]; then
    # A disk from an earlier host: it is the truth. This host's postgres user may have another uid.
    pgver=$(find /etc/postgresql -mindepth 1 -maxdepth 1 -printf '%f\n' | sort -n | tail -1)
    [[ -d $data_mnt/postgresql/$pgver/main ]] || die "the data disk has no Postgres $pgver cluster"
    chown -R postgres:postgres "$data_mnt/postgresql"
    # A disk set up before there was scratch space.
    if [[ ! -d $data_mnt/scratch ]]; then install -d -m 0755 -o root -g root "$data_mnt/scratch"; fi
  else
    data_copy
  fi
  data_fstab
  data_bind_all
  data_in_use || die "the data disk mounts are not in place"
  data_start_writers
  data_enable_quota
}

[[ $EUID -eq 0 ]] || die "run as root"
# shellcheck disable=SC1091
if [[ -r /etc/os-release ]]; then . /etc/os-release; fi
[[ ${ID:-} == debian ]] || die "Debian only (found ${ID:-unknown})"

if [[ $mode == apply ]]; then
  # --- firewall first: a package that starts listening on install (nginx on port 80) must meet the default-drop rules ----------
  pre=()
  for p in nftables netbase; do dpkg -s "$p" >/dev/null 2>&1 || pre+=("$p"); done   # netbase: /etc/protocols, which the rules name
  if ((${#pre[@]})); then
    apt-get update -qq
    apt-get install -y -qq --no-install-recommends "${pre[@]}" >/dev/null
    changed "packages: ${pre[*]}"
  fi
  # --- firewall ----------------------------------------------------------------------------------------------------------------
  install -d -m 0755 -o root -g root /etc/union "$nft_members"
  nft_rules | nft -c -f - || die "generated nftables rules do not validate"
  wrote=0
  write_file /etc/nftables.conf 0644 root:root < <(nft_rules)
  if ((wrote)) || ! nft list table inet union >/dev/null 2>&1; then
    nft_rules | nft -f -
    changed "nftables table union loaded"
  fi
  systemctl enable nftables >/dev/null 2>&1 || true

  # --- packages ---------------------------------------------------------------------------------------------------------------
  missing=()
  for p in "${PACKAGES[@]}"; do
    dpkg -s "$p" >/dev/null 2>&1 || missing+=("$p")
  done
  if ((${#missing[@]})); then
    apt-get update -qq
    apt-get install -y -qq --no-install-recommends "${missing[@]}" >/dev/null
    changed "packages: ${missing[*]}"
  fi
  if [[ $patch == apply ]]; then
    apt-get update -qq
    upgradable=$(apt-get -s -o Debug::NoLocking=1 upgrade | grep -c '^Inst ' || true)
    if ((upgradable > 0)); then
      apt-get -y -qq -o Dpkg::Options::=--force-confold upgrade >/dev/null
      changed "security and package upgrades ($upgradable)"
    fi
  fi

  # --- system users (the platform's own; app users belong to the deploy helper) -----------------------------------------------
  getent group union-edge >/dev/null || { groupadd --system union-edge; changed "group union-edge"; }
  getent group union-apps >/dev/null || { groupadd --system union-apps; changed "group union-apps"; }
  for u in union-edge union-deploy; do
    if ! getent passwd "$u" >/dev/null; then
      useradd --system --no-create-home --home-dir /nonexistent --shell /usr/sbin/nologin -g union-edge "$u"
      changed "user $u"
    fi
  done
  if ((signer_enabled)); then
    getent group union-fed >/dev/null || { groupadd --system union-fed; changed "group union-fed"; }
    if ! getent passwd union-fed >/dev/null; then
      useradd --system --no-create-home --home-dir /nonexistent --shell /usr/sbin/nologin -g union-fed union-fed
      changed "user union-fed"
    fi
  fi
  install -d -m 0755 -o root -g root /opt/union /etc/union /var/lib/union
  install -d -m 0700 -o root -g root /var/lib/union/state
  install -d -m 0755 -o root -g root /srv/apps /srv/scratch

  # --- data disk: before anything below writes data (Postgres settings, the origin key, the deploy state) ----------------------
  data_disk

  # --- postgres: unix socket only, one generic peer rule ----------------------------------------------------------------------
  pgver=$(find /etc/postgresql -mindepth 1 -maxdepth 1 -printf '%f\n' | sort -n | tail -1)
  [[ -n $pgver ]] || die "postgresql cluster not found"
  pgconf=/etc/postgresql/$pgver/main
  wrote=0
  write_file "$pgconf/conf.d/union.conf" 0644 root:root <<'PGC'
# managed by union converge
listen_addresses = ''
unix_socket_directories = '/var/run/postgresql'
unix_socket_permissions = 0777
shared_buffers = 128MB
max_connections = 50
PGC
  write_file "$pgconf/pg_hba.conf" 0640 postgres:postgres <<'HBA'
# managed by union converge: one generic rule, no per-app lines
local all postgres peer
local all all peer
HBA
  if ((wrote)); then
    systemctl restart postgresql
    changed "postgresql restarted"
  fi
  systemctl enable postgresql >/dev/null 2>&1 || true
  systemctl start postgresql
  # Apps may fill the host's memory; Postgres keeps its share. cgroup protection only reaches a service when every slice above it has
  # it too.
  wrote=0
  for unit in system.slice system-postgresql.slice postgresql@.service; do
    section=Slice
    if [[ $unit == *.service ]]; then section=Service; fi
    install -d -m 0755 -o root -g root "/etc/systemd/system/$unit.d"
    write_file "/etc/systemd/system/$unit.d/union-memory.conf" 0644 root:root < <(printf '# managed by union converge\n[%s]\nMemoryLow=%s\n' "$section" "$POSTGRES_MEMORY")
  done
  if ((wrote)); then systemctl daemon-reload; fi
  # The files cover the next start. A reload does not reach a cgroup that is already running, so set those directly.
  for unit in system.slice system-postgresql.slice "postgresql@$pgver-main.service"; do
    if [[ $(kernel_memory_low "$unit") != "$(numfmt --from=iec "$POSTGRES_MEMORY")" ]]; then
      systemctl set-property --runtime "$unit" "MemoryLow=$POSTGRES_MEMORY"
      changed "$unit keeps memory for Postgres"
    fi
  done
  # Tenant names must not leak between apps: the socket is connectable by every app user, so no role may list roles or databases, and
  # the maintenance databases are closed. Per-app databases are closed by the deploy helper (REVOKE CONNECT FROM PUBLIC).
  for _ in $(seq 1 30); do runuser -u postgres -- psql -qAtc 'select 1' >/dev/null 2>&1 && break; sleep 1; done
  # Catalog ACLs are per database (each carries its own pg_class rows), and new databases copy template1, so close template1 and
  # postgres. A grant to PUBLIC shows in the ACL as "=r/owner".
  # Besides the two catalogs, the views that show the same names: users and groups (pg_user, pg_group) and the statistics views that
  # carry every database's and every session's name (pg_stat_database, pg_stat_activity).
  name_views=(pg_database pg_roles pg_user pg_group pg_stat_database pg_stat_database_conflicts pg_stat_activity)
  regclasses=$(printf "'pg_catalog.%s'::regclass," "${name_views[@]}"); regclasses=${regclasses%,}
  for db in template1 postgres; do
    public_grants=$(runuser -u postgres -- psql -d "$db" -qAtc "select count(*) from pg_class where oid in ($regclasses) and relacl::text ~ '(^[{]|,)=r/'")
    if [[ $public_grants != 0 ]]; then
      args=()
      for v in "${name_views[@]}"; do args+=(-c "REVOKE SELECT ON pg_catalog.$v FROM PUBLIC"); done
      runuser -u postgres -- psql -d "$db" -q -v ON_ERROR_STOP=1 "${args[@]}"
      changed "postgres: $db: catalogs and views listing roles and databases closed to apps"
    fi
  done
  closed=$(runuser -u postgres -- psql -qAtc "select count(*) from pg_database where datname in ('postgres','template1') and has_database_privilege('public', oid, 'CONNECT')")
  if [[ $closed != 0 ]]; then
    runuser -u postgres -- psql -q -v ON_ERROR_STOP=1 -c 'REVOKE CONNECT ON DATABASE postgres FROM PUBLIC' -c 'REVOKE CONNECT ON DATABASE template1 FROM PUBLIC'
    changed "postgres: maintenance databases closed to apps"
  fi

  # --- unattended security updates and the reboot policy ----------------------------------------------------------------------
  write_file /etc/apt/apt.conf.d/52union-unattended 0644 root:root <<UA
// managed by union converge
Unattended-Upgrade::Origins-Pattern {
	"origin=Debian,codename=\${distro_codename}-security,label=Debian-Security";
	"origin=Debian,codename=\${distro_codename},label=Debian";
};
Unattended-Upgrade::Automatic-Reboot "true";
Unattended-Upgrade::Automatic-Reboot-WithUsers "true";
Unattended-Upgrade::Automatic-Reboot-Time "$window";
Unattended-Upgrade::Remove-Unused-Dependencies "true";
UA
  write_file /etc/apt/apt.conf.d/20auto-upgrades 0644 root:root <<'AU'
// managed by union converge
APT::Periodic::Update-Package-Lists "1";
APT::Periodic::Unattended-Upgrade "1";
AU
  # --- hardening: no password logins anywhere, no inbound ssh (nftables above also drops 22) ----------------------------------
  if [[ -d /etc/ssh/sshd_config.d ]]; then
    write_file /etc/ssh/sshd_config.d/50-union.conf 0644 root:root <<'SSH'
# managed by union converge
PasswordAuthentication no
KbdInteractiveAuthentication no
PermitRootLogin no
SSH
  fi
  # Nothing listens on the network but 443: no sshd (the serial console and run-command are the ways in) and no multicast name
  # resolution (LLMNR and mDNS listen on every interface). The firewall drops both already; this removes the listeners.
  install -d -m 0755 -o root -g root /etc/systemd/resolved.conf.d
  wrote=0
  write_file /etc/systemd/resolved.conf.d/50-union.conf 0644 root:root <<'RES'
# managed by union converge
[Resolve]
LLMNR=no
MulticastDNS=no
RES
  if ((wrote)) && systemctl is-active --quiet systemd-resolved; then systemctl restart systemd-resolved; fi
  for u in ssh.service ssh.socket sshd.service; do
    if systemctl cat "$u" >/dev/null 2>&1 && { systemctl is-active --quiet "$u" || systemctl is-enabled --quiet "$u"; }; then
      systemctl disable --now "$u" >/dev/null 2>&1 || true
      changed "$u disabled (no inbound ssh)"
    fi
  done
  # --- edge: origin key and CSR, certificate and client CA from the owner, nginx --------------------------------------------------
  install -d -m 0700 -o root -g root "$tls"
  install -d -m 0755 -o root -g root /etc/union/edge.d
  if [[ ! -s $tls/origin.key ]]; then
    (umask 077; openssl ecparam -name prime256v1 -genkey -noout -out "$tls/origin.key")
    changed "origin key generated (stays on this host)"
  fi
  chmod 0600 "$tls/origin.key"
  if ! [[ -s $tls/origin.csr ]] || ! openssl req -in "$tls/origin.csr" -noout -text | grep -qF "DNS:*.$domain"; then
    openssl req -new -key "$tls/origin.key" -subj "/O=union" -addext "subjectAltName=DNS:*.$domain,DNS:$domain" -out "$tls/origin.csr"
    changed "origin CSR written to $tls/origin.csr (sign it at the CDN once)"
  fi

  fetch_blob() { # fetch_blob <name> <dest>: read a blob with the host identity; the token is never printed
    local imds=${UNION_TEST_IMDS_URL:-"http://169.254.169.254/metadata/identity/oauth2/token?api-version=2018-02-01&resource=https://storage.azure.com/"} token
    token=$(curl -fsS --max-time 10 -H 'Metadata: true' "$imds" | sed -n 's/.*"access_token" *: *"\([^"]*\)".*/\1/p')
    [[ -n $token ]] || die "could not get a storage token from the host identity"
    # A blob the owner has not uploaded yet (404) is not an error: the candidate stays empty and the edge waits. Anything else is fatal.
    local code
    code=$(printf 'Authorization: Bearer %s\nx-ms-version: 2023-11-03\n' "$token" | curl -sS --max-time 30 -H @- -o "$2" -w '%{http_code}' "$blob_url/$1") \
      || die "could not read $1 from the platform storage"
    case $code in
      200) ;;
      404) : >"$2" ;;
      *)   : >"$2"; die "could not read $1 from the platform storage (HTTP $code)" ;;
    esac
  }
  candidate() { # candidate <local file or empty> <blob name> <out>: copy or fetch a candidate, empty out when there is none
    : >"$3"
    if [[ -n $1 ]]; then cp -- "$1" "$3"; elif [[ -n $blob_url ]]; then fetch_blob "$2" "$3"; fi
  }
  cand_dir=$(mktemp -d); trap 'rm -rf "$cand_dir"' EXIT
  candidate "$origin_file" origin.pem "$cand_dir/origin.pem"
  candidate "$ca_file" client-ca.pem "$cand_dir/client-ca.pem"

  if [[ -s $cand_dir/origin.pem ]]; then
    c=$cand_dir/origin.pem
    openssl x509 -in "$c" -noout 2>/dev/null || die "origin certificate refused: not a certificate"
    [[ $(openssl x509 -in "$c" -pubkey -noout | sha256sum) == "$(openssl pkey -in "$tls/origin.key" -pubout | sha256sum)" ]] \
      || die "origin certificate refused: does not match this host's key"
    openssl x509 -in "$c" -noout -ext subjectAltName | grep -qF "DNS:*.$domain" || die "origin certificate refused: does not cover *.$domain"
    openssl x509 -in "$c" -noout -checkend 604800 >/dev/null || die "origin certificate refused: expires within 7 days"
  fi
  if [[ -s $cand_dir/client-ca.pem ]]; then
    c=$cand_dir/client-ca.pem
    if ! grep -q 'BEGIN CERTIFICATE' "$c" || ! openssl x509 -in "$c" -noout 2>/dev/null; then die "client CA refused: not a certificate"; fi
    openssl x509 -in "$c" -noout -checkend 604800 >/dev/null || die "client CA refused: expires within 7 days"
  fi

  wrote=0
  if [[ -s $cand_dir/origin.pem ]]; then write_file "$tls/origin.crt" 0644 root:root <"$cand_dir/origin.pem"; fi
  if [[ -s $cand_dir/client-ca.pem ]]; then write_file "$tls/client-ca.pem" 0644 root:root <"$cand_dir/client-ca.pem"; fi
  edge_conf=$cand_dir/nginx.conf
  edge_config >"$edge_conf"
  if [[ -s $tls/origin.crt && -s $tls/client-ca.pem ]]; then
    nginx -t -c "$edge_conf" >/dev/null 2>&1 || die "generated edge config does not validate"
  fi
  write_file /etc/nginx/nginx.conf 0644 root:root <"$edge_conf"
  install -d -m 0755 -o root -g root /etc/systemd/system/nginx.service.d
  write_file /etc/systemd/system/nginx.service.d/union.conf 0644 root:root <<'UNIT'
# managed by union converge
[Service]
NoNewPrivileges=yes
PrivateTmp=yes
ProtectHome=yes
ProtectKernelTunables=yes
ProtectKernelModules=yes
ProtectControlGroups=yes
RestrictRealtime=yes
RestrictSUIDSGID=yes
LockPersonality=yes
SystemCallArchitectures=native
RestrictAddressFamilies=AF_UNIX AF_INET AF_INET6
UNIT
  if ((wrote)); then systemctl daemon-reload; fi
  # The debian package starts nginx on install with its default site; it runs only with our config, certificate and client CA.
  if [[ -s $tls/origin.crt && -s $tls/client-ca.pem ]]; then
    if ! systemctl is-active --quiet nginx; then
      systemctl enable --now nginx >/dev/null 2>&1
      changed "nginx started"
    elif ((wrote)); then
      systemctl restart nginx
      changed "nginx restarted"
    fi
  elif systemctl is-active --quiet nginx; then
    systemctl disable --now nginx >/dev/null 2>&1
    changed "nginx stopped (no origin certificate or client CA yet)"
  fi

  # --- deploy service: parser (unprivileged), helper (root, one socket), healthd (timer) ---------------------------------------
  if ((deploy_enabled)); then
    getent group union-deploy >/dev/null || { groupadd --system union-deploy; changed "group union-deploy"; }
    id -nG union-deploy | tr ' ' '\n' | grep -qx union-deploy || { usermod -aG union-deploy union-deploy; changed "union-deploy joined group union-deploy"; }
    install -d -m 0755 -o root -g root /opt/union/bin
    install -d -m 0700 -o root -g root /var/lib/union/work
    wrote=0
    write_file /etc/tmpfiles.d/union.conf 0644 root:root <<'TMPF'
# managed by union converge
d /run/union 0755 root root -
TMPF
    systemd-tmpfiles --create /etc/tmpfiles.d/union.conf
    # Binaries: from a local directory or the platform storage, and only with the sha256 the release names.
    for b in "${!dep_sha[@]}"; do
      src=$cand_dir/$b
      if [[ -n $bin_dir ]]; then cp -- "$bin_dir/$b" "$src" || die "binary $b not found in $bin_dir"; else fetch_blob "bin/$b" "$src"; fi
      [[ $(sha256sum "$src" | cut -d' ' -f1) == "${dep_sha[$b]}" ]] || die "binary $b does not match its pinned sha256"
      if ! cmp -s "$src" "/opt/union/bin/$b"; then
        install -m 0755 -o root -g root "$src" "/opt/union/bin/$b.new"; mv -f "/opt/union/bin/$b.new" "/opt/union/bin/$b"
        changed "/opt/union/bin/$b"; wrote=1
      fi
    done
    write_file /etc/union/deploy.conf 0644 root:root <<CONF
# managed by union converge: no secrets
tenant=$dep_tenant
audience-uri=$dep_aud_uri
audience-id=$dep_aud_id
images-url=$images_url
${backups_url:+backups-url=$backups_url}
domain=$domain
${login_url:+login-url=$login_url}
${imds_ep:+identity-endpoint=$imds_ep}
CONF
    # The helper is root, and its child processes (rootless podman) need the setuid newuidmap and newgidmap, so NoNewPrivileges stays
    # off and the sandbox is the part that does not interfere: a read-only /usr and /boot, no kernel modules or clock.
    # No PrivateTmp: a namespace user's rootless podman keeps a long-lived process that joins the mount namespace of whoever started
    # it, often this unit. A private /tmp is deleted when the unit restarts, and that user's next load or container then fails with
    # "no such file or directory". The helper writes its own temporary files only into its own directories.
    # Nothing here may hide part of /proc (ProtectKernelLogs and the like): the migration container is a child of this unit and the
    # kernel refuses its proc mount.
    # /etc stays writable (ProtectSystem=yes, not strict with a read-write bind): the shadow tools lock files there with hard links,
    # which a separate bind mount breaks.
    write_file /etc/systemd/system/union-deploy-helper.service 0644 root:root <<'UNIT'
# managed by union converge
[Unit]
Description=union deploy helper (privileged)
After=network-online.target postgresql.service
Wants=network-online.target
[Service]
ExecStart=/opt/union/bin/union-deploy-helper
Restart=on-failure
RestartSec=2
ProtectSystem=yes
ProtectKernelModules=yes
ProtectClock=yes
RestrictRealtime=yes
LockPersonality=yes
SystemCallArchitectures=native
MemoryMax=768M
TasksMax=512
[Install]
WantedBy=multi-user.target
UNIT
    write_file /etc/systemd/system/union-deploy-api.service 0644 root:root <<'UNIT'
# managed by union converge
[Unit]
Description=union deploy API (unprivileged parser)
After=network-online.target union-deploy-helper.service
Wants=network-online.target union-deploy-helper.service
[Service]
User=union-deploy
Group=union-deploy
ExecStart=/opt/union/bin/union-deploy-api
Restart=on-failure
RestartSec=2
NoNewPrivileges=yes
CapabilityBoundingSet=
AmbientCapabilities=
ProtectSystem=strict
ProtectHome=yes
PrivateTmp=yes
PrivateDevices=yes
ProtectKernelTunables=yes
ProtectKernelModules=yes
ProtectKernelLogs=yes
ProtectControlGroups=yes
ProtectClock=yes
ProtectProc=invisible
ProcSubset=pid
RestrictAddressFamilies=AF_UNIX AF_INET AF_INET6
RestrictNamespaces=yes
RestrictRealtime=yes
RestrictSUIDSGID=yes
LockPersonality=yes
MemoryDenyWriteExecute=yes
SystemCallArchitectures=native
SystemCallFilter=@system-service
SystemCallFilter=~@privileged @resources
UMask=0077
MemoryMax=192M
TasksMax=256
[Install]
WantedBy=multi-user.target
UNIT
    write_file /etc/systemd/system/union-healthd.service 0644 root:root <<'UNIT'
# managed by union converge
[Unit]
Description=union host health check
[Service]
Type=oneshot
ExecStart=/opt/union/bin/union-healthd
ProtectSystem=strict
ReadWritePaths=/run/union /var/lib/union
PrivateTmp=yes
# healthd measures each namespace's image store, which is under /home: that one tree is bound back, read-only. /root and /run/user
# stay empty.
ProtectHome=tmpfs
BindReadOnlyPaths=/home
ProtectKernelModules=yes
NoNewPrivileges=yes
MemoryMax=128M
UNIT
    write_file /etc/systemd/system/union-healthd.timer 0644 root:root <<'UNIT'
# managed by union converge
[Unit]
Description=union host health check, every minute
[Timer]
OnBootSec=20s
OnUnitActiveSec=60s
AccuracySec=5s
[Install]
WantedBy=timers.target
UNIT
    # Offsite backup: a daily timer runs the helper's `backup` mode, only when a backups container is configured. The unit is root (it
    # dumps every database as that database's own role and reads the host identity token) but cannot write outside its scratch space.
    if [[ -n $backups_url ]]; then
      write_file /etc/systemd/system/union-backup.service 0644 root:root <<'UNIT'
# managed by union converge
[Unit]
Description=union offsite database backup
After=network-online.target postgresql.service
Wants=network-online.target
[Service]
Type=oneshot
ExecStart=/opt/union/bin/union-deploy-helper backup
ProtectSystem=yes
PrivateTmp=yes
ProtectHome=yes
ProtectKernelModules=yes
TimeoutStartSec=6h
UNIT
      write_file /etc/systemd/system/union-backup.timer 0644 root:root <<'UNIT'
# managed by union converge
[Unit]
Description=union offsite database backup, daily
[Timer]
OnCalendar=*-*-* 03:30:00 UTC
RandomizedDelaySec=20min
Persistent=yes
[Install]
WantedBy=timers.target
UNIT
    fi
    if ((signer_enabled)); then
      # The federation signer (docs/WORKERS.md). It is its own user and unit, apart from the helper that handles untrusted images: it
      # holds the one signing key, listens on nothing and has no network at all. It reads the helper's list of opted-in apps and
      # writes each one's token file into a directory the helper made for it.
      install -d -m 0700 -o union-fed -g union-fed /var/lib/union/signer
      install -d -m 0750 -o root -g union-fed /etc/union/azure
      if [[ ! -e /etc/union/azure/apps.json ]]; then
        write_file /etc/union/azure/apps.json 0640 root:union-fed <<'LIST'
{"version":1,"apps":[]}
LIST
      fi
      write_file /etc/tmpfiles.d/union-azure.conf 0644 root:root <<'TMPF'
# managed by union converge
d /run/union-azure 0755 root root -
TMPF
      systemd-tmpfiles --create /etc/tmpfiles.d/union-azure.conf
      write_file /etc/union/signer.conf 0644 root:root <<CONF
# managed by union converge: no secrets
issuer=$signer_issuer
CONF
      # The key is made here, on the host, by the signer's own user, and is never printed: only the public half is, by `jwks`. A key
      # that already exists is never touched. Losing it costs a new key and a publish, not data (docs/RUNBOOK.md).
      if [[ ! -e /var/lib/union/signer/current.pem ]]; then
        runuser -u union-fed -- /opt/union/bin/union-signer init >/dev/null
        changed "signing key created: publish its public half before any app relies on it (docs/RUNBOOK.md)"
      fi
      write_file /etc/systemd/system/union-signer.service 0644 root:root <<'UNIT'
# managed by union converge
[Unit]
Description=union federation signer
[Service]
User=union-fed
Group=union-fed
ExecStart=/opt/union/bin/union-signer run
Restart=on-failure
RestartSec=5
NoNewPrivileges=yes
CapabilityBoundingSet=
AmbientCapabilities=
ProtectSystem=strict
ReadWritePaths=/run/union-azure
ProtectHome=yes
PrivateTmp=yes
PrivateDevices=yes
PrivateNetwork=yes
ProtectKernelTunables=yes
ProtectKernelModules=yes
ProtectKernelLogs=yes
ProtectControlGroups=yes
ProtectClock=yes
ProtectHostname=yes
ProtectProc=invisible
ProcSubset=pid
RestrictAddressFamilies=AF_UNIX
RestrictNamespaces=yes
RestrictRealtime=yes
RestrictSUIDSGID=yes
LockPersonality=yes
MemoryDenyWriteExecute=yes
SystemCallArchitectures=native
SystemCallFilter=@system-service
SystemCallFilter=~@privileged @resources
UMask=0077
MemoryMax=32M
TasksMax=32
CPUQuota=10%
[Install]
WantedBy=multi-user.target
UNIT
    fi
    if ((wrote)); then systemctl daemon-reload; fi
    if [[ -n $backups_url ]]; then
      systemctl enable union-backup.timer >/dev/null 2>&1
      systemctl is-active --quiet union-backup.timer || { systemctl start union-backup.timer; changed "union-backup.timer started"; }
    fi
    systemctl enable union-deploy-helper.service union-deploy-api.service union-healthd.timer >/dev/null 2>&1
    for u in union-deploy-helper union-deploy-api; do
      if ! systemctl is-active --quiet "$u"; then systemctl start "$u"; changed "$u started"
      elif ((wrote)); then systemctl restart "$u"; changed "$u restarted"; fi
    done
    systemctl is-active --quiet union-healthd.timer || { systemctl start union-healthd.timer; changed "union-healthd.timer started"; }
    if ((signer_enabled)); then
      systemctl enable union-signer.service >/dev/null 2>&1
      if ! systemctl is-active --quiet union-signer; then systemctl start union-signer; changed "union-signer started"
      elif ((wrote)); then systemctl restart union-signer; changed "union-signer restarted"; fi
    fi
  fi
fi

# --- verify ------------------------------------------------------------------------------------------------------------------
log "== verify"
expect() { # expect <description> <command...>: pass if the command succeeds
  local desc=$1; shift
  if "$@"; then pass "$desc"; else fail "$desc"; fi
}
# Capture once: `grep -q` closing a pipe early would kill the writer with SIGPIPE and fail the pipeline under pipefail.
rules=$(nft list table inet union 2>/dev/null || true)
pgver=$(find /etc/postgresql -mindepth 1 -maxdepth 1 -printf '%f\n' | sort -n | tail -1)
hba=/etc/postgresql/$pgver/main/pg_hba.conf
listeners=$(ss -ltnH | awk '{print $4}')
expect "nftables table union is loaded" test -n "$rules"
expect "input policy is drop" grep -q 'policy drop' <<<"$rules"
# shellcheck disable=SC2016  # the single-quoted scripts expand their own arguments
expect "only 443 is open" bash -c '! nft list chain inet union input | grep -E "dport" | grep -vE "dport (443|68)"'
expect "inbound tcp is 443 only" bash -c '[[ $(nft list chain inet union input | grep -c "tcp dport") == 1 ]]' 
expect "metadata and link-local denied to app uids" grep -q '169.254.0.0/16' <<<"$rules"
expect "metadata is for root only" grep -qE "skuid != 0 ip daddr $METADATA counter packets [0-9]+ bytes [0-9]+ drop" <<<"$rules"
expect "pg_hba has only the generic peer rules" bash -c '[[ $(grep -vcE "^\s*(#|\$)" "$1") == 2 ]] && ! grep -qE "^host" "$1"' _ "$hba"
# Loopback listeners (the deploy parser, the resolver stub, which ss prints with an interface suffix such as 127.0.0.53%lo) are local to
# the host and unreachable for app uids; anything else besides 443 is a failure.
expect "no non-loopback TCP listener besides 443 (listening: ${listeners//$'\n'/ })" bash -c '! grep -vE "^(127(\.[0-9]{1,3}){3}|\[::1\])(%[A-Za-z0-9_.-]+)?:|:443\$" <<<"$1" | grep -q .' _ "$listeners"
expect "web apps are capped at $WEB_CONNECTIONS connections" grep -q "ct count over $WEB_CONNECTIONS " <<<"$rules"
expect "batch apps are capped at $BATCH_CONNECTIONS connections" grep -q "ct count over $BATCH_CONNECTIONS " <<<"$rules"
expect "wire server limited to DNS for app uids" grep -qE "ip daddr $WIRE_SERVER counter packets [0-9]+ bytes [0-9]+ drop" <<<"$rules"
if [[ -s $tls/origin.crt ]]; then
  end=$(openssl x509 -in "$tls/origin.crt" -noout -enddate | cut -d= -f2)
  days=$(( ($(date -d "$end" +%s) - $(date +%s)) / 86400 ))
  expect "origin certificate has $days days left" test "$days" -ge 7
  if ((days < 90)); then log "info: the origin certificate expires in $days days: sign a new CSR at the CDN"; fi
else
  log "info: no origin certificate installed; sign $tls/origin.csr at the CDN and provide it (the edge stays stopped)"
fi
if [[ -s $tls/origin.crt && -s $tls/client-ca.pem ]]; then
  expect "nginx active" systemctl is-active --quiet nginx
  expect "edge config validates" nginx -t
  expect "edge requires the client certificate" grep -q 'ssl_verify_client optional' /etc/nginx/nginx.conf
fi
if ((deploy_enabled)); then
  for u in union-deploy-helper union-deploy-api; do expect "$u active" systemctl is-active --quiet "$u"; done
  expect "healthd timer active" systemctl is-active --quiet union-healthd.timer
  expect "the helper socket is root-owned, group union-deploy, mode 660" bash -c '[[ $(stat -c "%U:%G:%a" /run/union/helper.sock) == root:union-deploy:660 ]]'
  expect "the parser is not in the edge group" bash -c '! grep -E "^(Gid|Groups):" /proc/"$(pgrep -o -u union-deploy union-deploy)"/status | grep -qwF "$(getent group union-edge | cut -d: -f3)"'
  expect "the parser does not run as root" bash -c '[[ $(ps -o user:32= -C union-deploy-api) == union-deploy ]]'
  if ((signer_enabled)); then
    expect "union-signer active" systemctl is-active --quiet union-signer
    expect "the signer is a system account, apart from every app uid" bash -c '[[ $(id -u union-fed) -lt 1000 ]]'
    expect "the signer does not run as root" bash -c 'for _ in 1 2 3 4 5 6 7 8 9 10; do [[ $(ps -o user:32= -p "$(systemctl show -p MainPID --value union-signer)" | tr -d " ") == union-fed ]] && exit 0; sleep 1; done; exit 1'
    expect "the signer has no network" bash -c '[[ $(systemctl show -p PrivateNetwork --value union-signer) == yes ]]'
    expect "the signing key is the signer's alone, mode 400" bash -c '[[ $(stat -c "%U:%G:%a" /var/lib/union/signer/current.pem) == union-fed:union-fed:400 ]]'
    expect "the app list is root's, readable by the signer's group only" bash -c '[[ $(stat -c "%U:%G:%a" /etc/union/azure/apps.json) == root:union-fed:640 ]]'
    expect "token directories hang from a root-owned directory" bash -c '[[ $(stat -c "%U:%G:%a" /run/union-azure) == root:root:755 ]]'
  fi
  expect "the parser listens on loopback only" bash -c '! ss -ltnH | awk "{print \$4}" | grep -E ":8480\$" | grep -vqE "^(127\.0\.0\.1):"'
fi
expect "postgresql active" systemctl is-active --quiet postgresql
for unit in system.slice system-postgresql.slice "postgresql@$pgver-main.service"; do
  expect "$unit keeps memory for Postgres" test "$(kernel_memory_low "$unit")" = "$(numfmt --from=iec "$POSTGRES_MEMORY")"
done
if [[ -n $data_dev || -f $data_flag ]]; then
  for m in "${data_map[@]}"; do
    expect "${m%:*} is on the data disk (if never set up: run once with UNION_DATA_INIT=1)" data_bound "${m%:*}" "${m##*:}"
  done
  if [[ -n $data_dev ]] && has_project_quota; then
    if [[ $data_test != 1 ]]; then
      expect "disk quotas are enforced" bash -c 'findmnt --noheadings --output OPTIONS --mountpoint "$1" | grep -qw prjquota' _ "$data_mnt"
    fi
  else
    log "info: disk quotas are off, so no app can have scratch space (run once with UNION_DATA_QUOTA=1)"
  fi
fi
expect "automatic reboot policy set" grep -q 'Automatic-Reboot "true"' /etc/apt/apt.conf.d/52union-unattended
if [[ -f /var/run/reboot-required ]]; then log "info: a reboot is required (the night window handles it)"; fi

if [[ $mode == apply ]]; then log "converge: $changes change(s)"; fi
# healthd reads this: when verification last ran and whether it passed (world-readable, no content beyond a time and a verdict).
if [[ $mode != print-edge-config ]]; then
  install -d -m 0755 -o root -g root /var/lib/union
  printf '%s %s\n' "$(date +%s)" "$( ((fails == 0)) && echo ok || echo failed)" > /var/lib/union/.verify.new
  chmod 0644 /var/lib/union/.verify.new; mv -f /var/lib/union/.verify.new /var/lib/union/converge-verify
fi
((fails == 0)) || die "verify failed ($fails)"
