#!/usr/bin/env bash
# Runs OUTSIDE the union container, as the unprivileged user that owns it. Replaces the container with one from the given image, and puts
# the previous image back if the new one does not become healthy. The first run just starts it. Flags and volumes are fixed here.
#   UNION_DNS=<public resolver address> union-swap.sh <image>
# The resolver must be public: apps inherit it, and the firewall keeps them from private addresses.
# UNION_NAME (default union) names the container and prefixes its volumes; the test uses it to stay apart from a real one.
set -euo pipefail
new=${1:?usage: union-swap.sh <image>}
dns=${UNION_DNS:?set UNION_DNS to the address of a public resolver}
name=${UNION_NAME:-union}
export XDG_RUNTIME_DIR=${XDG_RUNTIME_DIR:-/run/user/$(id -u)}

start() {
  # 120 s to stop: an app may take 90. SYS_ADMIN, NET_ADMIN, /proc/sys and /dev/net/tun are for systemd's sandboxes, the firewall and the
  # apps' rootless containers; they hold inside the user namespace only.
  podman rm -f -i -t 120 "$name" >/dev/null
  podman run -d --name "$name" --systemd=always --cap-add=SYS_ADMIN --cap-add=NET_ADMIN --security-opt unmask=/proc/sys \
    --device /dev/net/tun --dns "$dns" -v "$name-etc:/etc/union" -v "$name-state:/var/lib/union" -v "$name-apps:/srv/apps" \
    -v "$name-pg:/var/lib/postgresql" -v "$name-pgconf:/etc/postgresql" -v "$name-home:/home" "$1" >/dev/null
}

healthy() { # converge succeeded and the platform's health answers through the edge; the apps are not asked
  local domain
  for _ in $(seq 180); do
    case $(podman exec "$name" systemctl is-active union-converge 2>/dev/null) in
      failed) podman exec "$name" journalctl -u union-converge -o cat --no-pager -n 20 >&2; return 1 ;;
      active)
        domain=$(podman exec "$name" sed -n 's/^UNION_EDGE_LABEL_DOMAIN=//p' /etc/union/host.env 2>/dev/null) || true
        if podman exec "$name" runuser -u union-tunnel -- curl -fsS --max-time 5 --unix-socket /run/union-edge/edge.sock \
          "http://union.${domain:-example.com}/healthz" >/dev/null 2>&1; then return 0; fi ;;
    esac
    sleep 2
  done
  return 1
}

podman image exists "$new" || { echo "no such image: $new" >&2; exit 2; }
prev=$(podman inspect --type container -f '{{.Image}}' "$name" 2>/dev/null) || prev=
if start "$new" && healthy; then
  echo "running $new"
  # Healthy without settings means only the generic health answer: say so rather than look deployed.
  podman exec "$name" test -s /etc/union/host.env || echo "warning: no /etc/union/host.env, so the deploy service and the tunnel are off" >&2
  exit 0
fi
echo "not healthy: $new" >&2
[[ -n $prev ]] || exit 1
if start "$prev" && healthy; then echo "rolled back to the previous image" >&2; else echo "ROLLBACK FAILED: the previous image runs but is not healthy" >&2; fi
exit 1
