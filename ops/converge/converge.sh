#!/usr/bin/env bash
# union converge: idempotent desired state for the host. Run as root on a bare Debian stable VM (arm64 or amd64).
# Modes: apply (default: converge, then verify), verify (check only), print-edge-config (print the edge config apply would install).
# Bash, not zsh: it runs on a bare VM. Everything it installs is generic; it never touches app namespaces (the deploy helper owns those).
# Environment (all optional; test overrides are marked):
#   UNION_EDGE_LABEL_DOMAIN  public wildcard domain, example.com form (default: example.com)
#   UNION_REBOOT_WINDOW      HH:MM, local time, for the automatic reboot (default 03:30)
#   UNION_PATCH              apply | dry-run (default apply; dry-run skips the package upgrade, test only)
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
window=${UNION_REBOOT_WINDOW:-03:30}
patch=${UNION_PATCH:-apply}
[[ $domain =~ ^([a-z0-9]([a-z0-9-]*[a-z0-9])?\.)+[a-z]{2,}$ ]] || die "UNION_EDGE_LABEL_DOMAIN is not a plain domain name"
[[ $window =~ ^([01][0-9]|2[0-3]):[0-5][0-9]$ ]]             || die "UNION_REBOOT_WINDOW must be HH:MM"
[[ $patch == apply || $patch == dry-run ]]                    || die "UNION_PATCH must be apply or dry-run"
case $mode in apply | verify | print-edge-config) ;; *) die "usage: converge.sh [apply|verify|print-edge-config]" ;; esac

# --- desired state -----------------------------------------------------------------------------------------------------------
# The link-local metadata address, link-local, RFC 1918, CGNAT and loopback are denied to app uids (apps need only the internet).
# Apps are unix users in the range below; the deploy helper creates them. Egress to loopback is denied except the edge reaches apps
# over unix sockets, so no loopback exception is needed.
APP_UID_MIN=20000
APP_UID_MAX=29999
WIRE_SERVER=168.63.129.16   # Azure platform address: DNS, guest agent. The metadata address is in the denied set (link-local).
PACKAGES=(nftables postgresql unattended-upgrades podman uidmap passt dbus-user-session ca-certificates curl)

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
    # Apps may use the platform resolver (it lives on the wire-server address) and nothing else there: the wire server also serves
    # extension and run-command settings.
    meta skuid >= $APP_UID_MIN meta skuid <= $APP_UID_MAX ip daddr $WIRE_SERVER udp dport 53 accept
    meta skuid >= $APP_UID_MIN meta skuid <= $APP_UID_MAX ip daddr $WIRE_SERVER tcp dport 53 accept
    meta skuid >= $APP_UID_MIN meta skuid <= $APP_UID_MAX ip daddr $WIRE_SERVER counter drop
    meta skuid >= $APP_UID_MIN meta skuid <= $APP_UID_MAX ip daddr @denied_v4 counter drop
    meta skuid >= $APP_UID_MIN meta skuid <= $APP_UID_MAX ip6 daddr @denied_v6 counter drop
  }
}
NFT
}

edge_config() {
  # Placeholder skeleton: one catch-all that closes unknown hosts. The deploy helper regenerates per-label blocks from the label table.
  cat <<EDGE
# managed by union converge
*.${domain} {
	abort
}
EDGE
}

if [[ $mode == print-edge-config ]]; then edge_config; exit 0; fi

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

[[ $EUID -eq 0 ]] || die "run as root"
# shellcheck disable=SC1091
if [[ -r /etc/os-release ]]; then . /etc/os-release; fi
[[ ${ID:-} == debian ]] || die "Debian only (found ${ID:-unknown})"

if [[ $mode == apply ]]; then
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
  install -d -m 0755 -o root -g root /opt/union /etc/union /var/lib/union
  install -d -m 0700 -o root -g root /var/lib/union/state
  install -d -m 0755 -o root -g root /srv/apps

  # --- firewall ----------------------------------------------------------------------------------------------------------------
  nft_rules | nft -c -f - || die "generated nftables rules do not validate"
  wrote=0
  write_file /etc/nftables.conf 0644 root:root < <(nft_rules)
  if ((wrote)) || ! nft list table inet union >/dev/null 2>&1; then
    nft_rules | nft -f -
    changed "nftables table union loaded"
  fi
  systemctl enable nftables >/dev/null 2>&1 || true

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
  # Tenant names must not leak between apps: the socket is connectable by every app user, so no role may list roles or databases, and
  # the maintenance databases are closed. Per-app databases are closed by the deploy helper (REVOKE CONNECT FROM PUBLIC).
  for _ in $(seq 1 30); do runuser -u postgres -- psql -qAtc 'select 1' >/dev/null 2>&1 && break; sleep 1; done
  # Catalog ACLs are per database (each carries its own pg_class rows), and new databases copy template1, so close template1 and
  # postgres. A grant to PUBLIC shows in the ACL as "=r/owner".
  for db in template1 postgres; do
    public_grants=$(runuser -u postgres -- psql -d "$db" -qAtc "select count(*) from pg_class where oid in ('pg_catalog.pg_database'::regclass, 'pg_catalog.pg_roles'::regclass) and relacl::text ~ '(^[{]|,)=r/'")
    if [[ $public_grants != 0 ]]; then
      runuser -u postgres -- psql -d "$db" -q -v ON_ERROR_STOP=1 \
        -c 'REVOKE SELECT ON pg_catalog.pg_database FROM PUBLIC' -c 'REVOKE SELECT ON pg_catalog.pg_roles FROM PUBLIC'
      changed "postgres: $db: catalogs listing roles and databases closed to apps"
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
  write_file /etc/union/edge.conf 0644 root:root < <(edge_config)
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
expect "pg_hba has only the generic peer rules" bash -c '[[ $(grep -vcE "^\s*(#|\$)" "$1") == 2 ]] && ! grep -qE "^host" "$1"' _ "$hba"
expect "no TCP listener besides 443 (listening: ${listeners//$'\n'/ })" bash -c '! grep -vE ":443\$" <<<"$1" | grep -q .' _ "$listeners"
expect "wire server limited to DNS for app uids" grep -qE "ip daddr $WIRE_SERVER counter packets [0-9]+ bytes [0-9]+ drop" <<<"$rules"
expect "postgresql active" systemctl is-active --quiet postgresql
expect "automatic reboot policy set" grep -q 'Automatic-Reboot "true"' /etc/apt/apt.conf.d/52union-unattended
if [[ -f /var/run/reboot-required ]]; then log "info: a reboot is required (the night window handles it)"; fi

if [[ $mode == apply ]]; then log "converge: $changes change(s)"; fi
((fails == 0)) || die "verify failed ($fails)"
