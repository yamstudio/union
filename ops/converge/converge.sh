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
#   Deploy service (all of the first four enable it; none is a secret, and none is ever committed):
#   UNION_DEPLOY_TENANT, UNION_DEPLOY_AUDIENCE_URI, UNION_DEPLOY_AUDIENCE_ID, UNION_IMAGES_URL (https URL of the images container)
#   UNION_DEPLOY_SHA256_API / _HELPER / _HEALTHD   expected sha256 of each binary (required when enabled; checked before install)
#   UNION_DEPLOY_BIN_DIR     local directory holding the three binaries (otherwise read from UNION_EDGE_BLOB_URL/bin/)
#   UNION_LOGIN_URL, UNION_IDENTITY_ENDPOINT        optional overrides (identity endpoint: loopback or link-local only; test)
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
  for b in "${!dep_sha[@]}"; do
    [[ ${dep_sha[$b]} =~ ^[0-9a-f]{64}$ ]] || die "a sha256 for $b is required (UNION_DEPLOY_SHA256_*)"
  done
  deploy_enabled=1
fi
case $mode in apply | verify | print-edge-config) ;; *) die "usage: converge.sh [apply|verify|print-edge-config]" ;; esac

# --- desired state -----------------------------------------------------------------------------------------------------------
# The link-local metadata address, link-local, RFC 1918, CGNAT and loopback are denied to app uids (apps need only the internet).
# Apps are unix users in the range below; the deploy helper creates them. Egress to loopback is denied except the edge reaches apps
# over unix sockets, so no loopback exception is needed.
APP_UID_MIN=20000
APP_UID_MAX=29999
WIRE_SERVER=168.63.129.16   # Azure platform address: DNS, guest agent. The metadata address is in the denied set (link-local).
PACKAGES=(nftables nginx openssl postgresql unattended-upgrades podman uidmap passt dbus-user-session ca-certificates curl)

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
  # --- firewall first: a package that starts listening on install (nginx on port 80) must meet the default-drop rules ----------
  pre=()
  for p in nftables netbase; do dpkg -s "$p" >/dev/null 2>&1 || pre+=("$p"); done   # netbase: /etc/protocols, which the rules name
  if ((${#pre[@]})); then
    apt-get update -qq
    apt-get install -y -qq --no-install-recommends "${pre[@]}" >/dev/null
    changed "packages: ${pre[*]}"
  fi
  # --- firewall ----------------------------------------------------------------------------------------------------------------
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
  install -d -m 0755 -o root -g root /opt/union /etc/union /var/lib/union
  install -d -m 0700 -o root -g root /var/lib/union/state
  install -d -m 0755 -o root -g root /srv/apps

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
    for b in union-deploy-api union-deploy-helper union-healthd; do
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
    # off and the sandbox is the part that does not interfere: a read-only /usr and /boot, private /tmp, no kernel modules or clock.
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
PrivateTmp=yes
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
ProtectHome=yes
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
expect "pg_hba has only the generic peer rules" bash -c '[[ $(grep -vcE "^\s*(#|\$)" "$1") == 2 ]] && ! grep -qE "^host" "$1"' _ "$hba"
# Loopback listeners (the deploy parser, the resolver stub, which ss prints with an interface suffix such as 127.0.0.53%lo) are local to
# the host and unreachable for app uids; anything else besides 443 is a failure.
expect "no non-loopback TCP listener besides 443 (listening: ${listeners//$'\n'/ })" bash -c '! grep -vE "^(127(\.[0-9]{1,3}){3}|\[::1\])(%[A-Za-z0-9_.-]+)?:|:443\$" <<<"$1" | grep -q .' _ "$listeners"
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
  expect "the parser does not run as root" bash -c '[[ $(ps -o user:32= -C union-deploy-api) == union-deploy ]]'
  expect "the parser listens on loopback only" bash -c '! ss -ltnH | awk "{print \$4}" | grep -E ":8480\$" | grep -vqE "^(127\.0\.0\.1):"'
fi
expect "postgresql active" systemctl is-active --quiet postgresql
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
