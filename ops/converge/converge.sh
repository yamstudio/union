#!/usr/bin/env bash
# shellcheck disable=SC2016  # the verify steps pass single-quoted scripts to bash -c on purpose
# union converge: writes the platform's configuration inside the union container, idempotently. The image (ops/image) brings the packages,
# the platform's accounts and the binaries, and runs this at every start (union-converge.service); state lives on volumes.
# Modes: apply (default: converge, then verify), verify (check only), print-edge-config (print the edge config apply would install).
# Everything it writes is generic; it never touches app namespaces (the deploy helper owns those).
# Settings, all optional, none a secret: UNION_NAME=value lines in /etc/union/host.env. A variable already in the environment wins.
#   UNION_EDGE_LABEL_DOMAIN  public wildcard domain, example.com form (default: example.com)
#   UNION_TUNNEL_ID          the tunnel the owner created; its credentials go to /etc/union/tunnel/credentials.json by hand
#   Deploy service (these five enable it):
#   UNION_DEPLOY_TENANT, UNION_DEPLOY_AUDIENCE_URI, UNION_DEPLOY_AUDIENCE_ID, UNION_IMAGES_URL (https URL of the images container)
#   UNION_IDENTITY_CLIENT_ID  the app registration the host signs in as, holding the certificate converge makes (/etc/union/identity.crt)
#   UNION_BACKUPS_URL        https URL of the backups container; turns the daily offsite backup on
#   UNION_LOGIN_URL          the Entra origin (test only)
#   UNION_SIGNER_ISSUER      turns the federation signer on (needs the deploy service): https URL where the owner publishes the signer's
#                            public key, without a trailing slash; it is in every app's federated credential, so it cannot change once
#                            apps trust it
set -euo pipefail
umask 022

mode=${1:-apply}
changes=0
fails=0

log()     { printf '%s\n' "$*"; }
changed() { changes=$((changes + 1)); log "changed: $*"; }
die()     { printf 'converge: %s\n' "$*" >&2; exit 1; }
pass()    { log "ok: $*"; }
fail()    { fails=$((fails + 1)); log "FAIL: $*"; }

# --- inputs, validated before anything changes -------------------------------------------------------------------------------
host_env=/etc/union/host.env
if [[ -f $host_env ]]; then # read as data, never run
  while IFS= read -r line || [[ -n $line ]]; do
    [[ $line =~ ^[[:space:]]*(#|$) ]] && continue
    [[ $line =~ ^(UNION_[A-Z0-9_]+)=(.*)$ ]] || die "$host_env: every line must be UNION_NAME=value"
    if [[ ! -v ${BASH_REMATCH[1]} ]]; then declare "${BASH_REMATCH[1]}=${BASH_REMATCH[2]}"; fi
  done <"$host_env"
fi
domain=${UNION_EDGE_LABEL_DOMAIN:-example.com}
edge_sock=/run/union-edge/edge.sock
tunnel=/etc/union/tunnel
tunnel_id=${UNION_TUNNEL_ID:-}
guid='^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$'
[[ -z $tunnel_id || $tunnel_id =~ $guid ]] || die "UNION_TUNNEL_ID must be a GUID"
[[ $domain =~ ^([a-z0-9]([a-z0-9-]*[a-z0-9])?\.)+[a-z]{2,}$ ]] || die "UNION_EDGE_LABEL_DOMAIN is not a plain domain name"
dep_tenant=${UNION_DEPLOY_TENANT:-}; dep_aud_uri=${UNION_DEPLOY_AUDIENCE_URI:-}; dep_aud_id=${UNION_DEPLOY_AUDIENCE_ID:-}
images_url=${UNION_IMAGES_URL:-}; backups_url=${UNION_BACKUPS_URL:-}; login_url=${UNION_LOGIN_URL:-}; id_client=${UNION_IDENTITY_CLIENT_ID:-}
signer_issuer=${UNION_SIGNER_ISSUER:-}
deploy_enabled=0
signer_enabled=0
url='^https://[a-z0-9.-]+(:[0-9]{1,5})?(/[A-Za-z0-9._~/-]*[A-Za-z0-9._~-])?$'
if [[ -n $dep_tenant$dep_aud_uri$dep_aud_id$images_url$id_client ]]; then
  [[ $dep_tenant =~ $guid && $dep_aud_id =~ $guid ]]       || die "UNION_DEPLOY_TENANT and UNION_DEPLOY_AUDIENCE_ID must be GUIDs"
  [[ $dep_aud_uri =~ ^api://[A-Za-z0-9._-]{1,128}$ ]]       || die "UNION_DEPLOY_AUDIENCE_URI must be api://<name>"
  [[ $images_url =~ $url ]]                                 || die "UNION_IMAGES_URL must be an https URL without a trailing slash"
  [[ $id_client =~ $guid ]]                                 || die "UNION_IDENTITY_CLIENT_ID must be a GUID"
  [[ -z $backups_url || $backups_url =~ $url ]]             || die "UNION_BACKUPS_URL must be an https URL without a trailing slash"
  [[ -z $login_url || $login_url =~ ^https://[a-z0-9.-]+(:[0-9]{1,5})?$ ]] || die "UNION_LOGIN_URL must be an https origin"
  if [[ -n $signer_issuer ]]; then
    [[ $signer_issuer =~ $url && $signer_issuer != *..* ]]  || die "UNION_SIGNER_ISSUER must be an https URL without a trailing slash"
    signer_enabled=1
  fi
  deploy_enabled=1
elif [[ -n $signer_issuer ]]; then
  die "UNION_SIGNER_ISSUER needs the deploy service (UNION_DEPLOY_* and UNION_IMAGES_URL)"
fi
case $mode in apply | verify | print-edge-config) ;; *) die "usage: converge [apply|verify|print-edge-config]" ;; esac

# --- desired state -----------------------------------------------------------------------------------------------------------
# Link-local, RFC 1918, CGNAT and loopback are denied to app uids (apps need only the internet, and so a public resolver).
# Apps are unix users in the range below; the deploy helper creates them. The edge reaches apps over unix sockets, so no loopback
# exception is needed.
APP_UID_MIN=20000
APP_UID_MAX=29999
SIGNER_UID=985              # pinned like the accounts in ops/image/Containerfile: it owns files on a volume
# Connections one app may have open at once, outgoing, by class (the deploy helper puts batch apps in the batch_uids set).
WEB_CONNECTIONS=256
BATCH_CONNECTIONS=2000
nft_members=/etc/union/nft.d   # written by the deploy helper, included by the rules so a reload and a new container keep them
POSTGRES_MEMORY=256M           # memory the kernel reclaims from others before it takes it from Postgres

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
    meta skuid >= $APP_UID_MIN meta skuid <= $APP_UID_MAX ip daddr @denied_v4 counter drop
    meta skuid >= $APP_UID_MIN meta skuid <= $APP_UID_MAX ip6 daddr @denied_v6 counter drop
    # The tunnel reaches the internet and a resolver wherever that is, and the edge only through its socket.
    meta skuid "union-tunnel" udp dport 53 accept
    meta skuid "union-tunnel" tcp dport 53 accept
    meta skuid "union-tunnel" ip daddr @denied_v4 counter drop
    meta skuid "union-tunnel" ip6 daddr @denied_v6 counter drop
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
		listen unix:$edge_sock;
		server_name union.${domain};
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
		listen unix:$edge_sock;
		server_name union.${domain};
		location = /healthz { return 200; }
		location / { return 444; }
	}
DEP
  fi
}

edge_config() {
  # The edge: nginx on a unix socket that only the tunnel's user (and root) can reach; nothing listens on the network. Every unknown
  # host is closed without a response. Per-label blocks are generated by the deploy helper into /etc/union/edge.d from the label table,
  # never from caller text.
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
	add_header X-Content-Type-Options nosniff always;
	add_header Strict-Transport-Security "max-age=31536000" always;

	# The client address an app may trust. Every request arrives through the CDN's tunnel; the CDN appends the address it saw to
	# X-Forwarded-For, and whatever the client sent comes before that, so only the LAST entry is trustworthy.
	# Apps get it as X-Real-IP and as the whole of X-Forwarded-For (a client-supplied chain is never passed on).
	map \$http_x_forwarded_for \$union_client_ip {
		default \$remote_addr;
		"~(?<last>[0-9a-fA-F.:]+)\s*\$" \$last;
	}

	# Unknown host: close the connection.
	server {
		listen unix:$edge_sock default_server;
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

[[ $EUID -eq 0 ]] || die "run as root"

if [[ $mode == apply ]]; then
  install -d -m 0755 -o root -g root /etc/union "$nft_members" /etc/union/edge.d /var/lib/union /srv/apps
  install -d -m 0700 -o root -g root /var/lib/union/state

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
  [[ -x /usr/lib/postgresql/$pgver/bin/postgres ]] || die "the volumes hold a Postgres $pgver cluster, which this image cannot run"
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

  # --- unattended security updates --------------------------------------------------------------------------------------------
  write_file /etc/apt/apt.conf.d/52union-unattended 0644 root:root <<'UA'
// managed by union converge
Unattended-Upgrade::Origins-Pattern {
	"origin=Debian,codename=${distro_codename}-security,label=Debian-Security";
	"origin=Debian,codename=${distro_codename},label=Debian";
	"site=pkg.cloudflare.com";
};
Unattended-Upgrade::Remove-Unused-Dependencies "true";
UA
  write_file /etc/apt/apt.conf.d/20auto-upgrades 0644 root:root <<'AU'
// managed by union converge
APT::Periodic::Update-Package-Lists "1";
APT::Periodic::Unattended-Upgrade "1";
AU

  # --- host identity: made before anything needs it, because the app registration it signs in as is created with the certificate --
  if [[ ! -s /etc/union/identity.pem ]]; then
    made=$(mktemp -d)
    openssl req -x509 -newkey rsa:3072 -nodes -days 730 -subj "/CN=union host" -keyout "$made/key" -out "$made/crt" 2>/dev/null \
      || die "could not create the host identity certificate"
    (umask 077; cat "$made/key" "$made/crt" >"$made/pem")
    install -m 0644 -o root -g root "$made/crt" /etc/union/identity.crt
    install -m 0600 -o root -g root "$made/pem" /etc/union/identity.pem
    rm -rf "$made"
    changed "host identity certificate: give /etc/union/identity.crt to the identity layer"
  fi

  # --- edge: nginx on its socket ------------------------------------------------------------------------------------------------
  wrote=0
  echo "d /run/union-edge 0750 root union-tunnel -" | write_file /etc/tmpfiles.d/union-edge.conf 0644 root:root
  systemd-tmpfiles --create /etc/tmpfiles.d/union-edge.conf
  edge_conf=$(mktemp); trap 'rm -f "$edge_conf"' EXIT
  edge_config >"$edge_conf"
  nginx -t -c "$edge_conf" >/dev/null 2>&1 || die "generated edge config does not validate"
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
# A socket left by a crash would stop the next start.
ExecStartPre=/bin/rm -f /run/union-edge/edge.sock
UNIT
  if ((wrote)); then systemctl daemon-reload; fi
  if ! systemctl is-active --quiet nginx; then
    systemctl enable --now nginx >/dev/null 2>&1
    changed "nginx started"
  elif ((wrote)); then
    systemctl restart nginx
    changed "nginx restarted"
  fi

  # --- tunnel: cloudflared connects out to the CDN and hands every request to the edge's socket. Without the owner's credentials file
  # the unit stays stopped and nothing is reachable from outside -----------------------------------------------------------------
  install -d -m 0750 -o root -g union-tunnel "$tunnel"
  wrote=0
  if [[ -n $tunnel_id ]]; then
    write_file "$tunnel/config.yml" 0640 root:union-tunnel <<CFG
# managed by union converge. One rule for every app: nginx routes by host name, so a new app changes nothing here.
tunnel: $tunnel_id
credentials-file: $tunnel/credentials.json
no-autoupdate: true
ingress:
  - hostname: "*.$domain"
    service: unix:$edge_sock
  - service: http_status:404
CFG
  fi
  if [[ -f $tunnel/credentials.json && $(stat -c '%U:%G:%a' "$tunnel/credentials.json") != root:union-tunnel:640 ]]; then
    chown root:union-tunnel "$tunnel/credentials.json"; chmod 0640 "$tunnel/credentials.json"
    changed "tunnel credentials readable by the tunnel's user only"
  fi
  write_file /etc/systemd/system/union-cloudflared.service 0644 root:root <<'UNIT'
# managed by union converge
[Unit]
Description=union tunnel to the CDN
After=network-online.target nginx.service
Wants=network-online.target
ConditionPathExists=/etc/union/tunnel/config.yml
ConditionPathExists=/etc/union/tunnel/credentials.json
[Service]
User=union-tunnel
Group=union-tunnel
ExecStart=/usr/bin/cloudflared --config /etc/union/tunnel/config.yml tunnel run
Restart=on-failure
RestartSec=10
NoNewPrivileges=yes
ProtectSystem=strict
ProtectHome=yes
PrivateTmp=yes
PrivateDevices=yes
ProtectKernelTunables=yes
ProtectKernelModules=yes
ProtectControlGroups=yes
CapabilityBoundingSet=
RestrictAddressFamilies=AF_UNIX AF_INET AF_INET6 AF_NETLINK
RestrictSUIDSGID=yes
LockPersonality=yes
MemoryMax=256M
[Install]
WantedBy=multi-user.target
UNIT
  if ((wrote)); then systemctl daemon-reload; fi
  systemctl enable union-cloudflared >/dev/null 2>&1
  if [[ -f $tunnel/config.yml && -f $tunnel/credentials.json ]]; then
    if ! systemctl is-active --quiet union-cloudflared; then systemctl start union-cloudflared; changed "union-cloudflared started"
    elif ((wrote)); then systemctl restart union-cloudflared; changed "union-cloudflared restarted"; fi
  fi

  # --- deploy service: parser (unprivileged), helper (root, one socket), healthd (timer) ---------------------------------------
  if ((deploy_enabled)); then
    install -d -m 0700 -o root -g root /var/lib/union/work
    wrote=0
    write_file /etc/tmpfiles.d/union.conf 0644 root:root <<'TMPF'
# managed by union converge
d /run/union 0755 root root -
TMPF
    systemd-tmpfiles --create /etc/tmpfiles.d/union.conf
    write_file /etc/union/deploy.conf 0644 root:root <<CONF
# managed by union converge: no secrets
tenant=$dep_tenant
audience-uri=$dep_aud_uri
audience-id=$dep_aud_id
images-url=$images_url
${backups_url:+backups-url=$backups_url}
domain=$domain
${login_url:+login-url=$login_url}
identity-client-id=$id_client
identity-credential=/etc/union/identity.pem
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
    # Offsite backup: a daily timer runs the helper's `backup` mode, only when a backups container is configured. The unit is root: it
    # dumps every database as that database's own role and reads the host identity.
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
      # The account exists only here: an app that asks for a token file is refused on a host without it.
      if ! getent passwd union-fed >/dev/null; then
        groupadd --system --gid $SIGNER_UID union-fed
        useradd --system --uid $SIGNER_UID --gid union-fed --no-create-home --home-dir /nonexistent --shell /usr/sbin/nologin union-fed
        changed "user union-fed"
      fi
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
expect "no inbound port is open" bash -c '! nft list chain inet union input | grep -q dport'
expect "private and link-local ranges denied to app uids" bash -c 'grep -q "169\.254\.0\.0/16" <<<"$1" && grep -qE "skuid $2-$3 ip daddr @denied_v4 .*drop" <<<"$1" && grep -qE "skuid $2-$3 ip6 daddr @denied_v6 .*drop" <<<"$1"' _ "$rules" "$APP_UID_MIN" "$APP_UID_MAX"
expect "pg_hba has only the generic peer rules" bash -c '[[ $(grep -vcE "^\s*(#|\$)" "$1") == 2 ]] && ! grep -qE "^host" "$1"' _ "$hba"
# Loopback listeners (the deploy parser, or a resolver stub, which ss prints with an interface suffix such as 127.0.0.53%lo) are local to
# the container and unreachable for app uids; anything else is a failure.
expect "no non-loopback TCP listener (listening: ${listeners//$'\n'/ })" bash -c '! grep -vE "^(127(\.[0-9]{1,3}){3}|\[::1\])(%[A-Za-z0-9_.-]+)?:" <<<"$1" | grep -q .' _ "$listeners"
expect "web apps are capped at $WEB_CONNECTIONS connections" grep -q "ct count over $WEB_CONNECTIONS " <<<"$rules"
expect "batch apps are capped at $BATCH_CONNECTIONS connections" grep -q "ct count over $BATCH_CONNECTIONS " <<<"$rules"
expect "nginx active" systemctl is-active --quiet nginx
expect "edge config validates" nginx -t -q
expect "edge listens only on its socket" bash -c '! grep -rE "listen +(\[::\]:)?[0-9]" /etc/nginx/nginx.conf /etc/union/edge.d'
expect "the edge socket directory is closed to other users" bash -c '[[ $(stat -c %a:%U:%G /run/union-edge) == 750:root:union-tunnel ]]'
if [[ -f $tunnel/config.yml && -f $tunnel/credentials.json ]]; then expect "tunnel running" systemctl is-active --quiet union-cloudflared
else log "info: no tunnel id or credentials, so the tunnel is stopped and nothing is reachable from outside"; fi
expect "the host identity key is root's alone" bash -c '[[ $(stat -c %a:%U /etc/union/identity.pem) == 600:root ]]'
days=$(( ($(date -d "$(openssl x509 -in /etc/union/identity.crt -noout -enddate | cut -d= -f2)" +%s) - $(date +%s)) / 86400 ))
expect "the host identity certificate has $days days left" test "$days" -ge 7
if ((days < 90)); then log "info: the host identity certificate expires in $days days (docs/RUNBOOK.md, \"Renewal and rotation\")"; fi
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
expect "security updates are on" bash -c '[[ $(apt-config dump APT::Periodic::Unattended-Upgrade) == *\"1\"* ]] && systemctl is-enabled --quiet apt-daily-upgrade.timer'

if [[ $mode == apply ]]; then log "converge: $changes change(s)"; fi
# healthd reads this: when verification last ran and whether it passed (world-readable, no content beyond a time and a verdict).
printf '%s %s\n' "$(date +%s)" "$( ((fails == 0)) && echo ok || echo failed)" > /var/lib/union/.verify.new
chmod 0644 /var/lib/union/.verify.new; mv -f /var/lib/union/.verify.new /var/lib/union/converge-verify
((fails == 0)) || die "verify failed ($fails)"
