#!/usr/bin/env bash
# Only disposable Linux/amd64 hosts on an isolated private subnet. The
# coordinator is plaintext. Its port must be unreachable by other clients.
set -euo pipefail
umask 077
cd "$(dirname "$0")/.."
case "${1:-}" in
  --prepare)
    export ATOMOS_OWNER_IP=10.44.0.1 ATOMOS_PEER_IP=10.44.0.2
    ;;
  --run)
    : "${ATOMOS_OWNER_SSH:?SSH alias required}" "${ATOMOS_PEER_SSH:?SSH alias required}"
    : "${ATOMOS_OWNER_IP:?private IPv4 required}" "${ATOMOS_PEER_IP:?private IPv4 required}"
    [[ "$ATOMOS_OWNER_SSH" != "$ATOMOS_PEER_SSH" ]] || exit 1
    for alias in "$ATOMOS_OWNER_SSH" "$ATOMOS_PEER_SSH"; do
      [[ "$alias" =~ ^[a-zA-Z0-9][a-zA-Z0-9._-]*$ ]] || exit 1
    done
    ;;
  *) echo 'Use --prepare for a local check, or --run for isolated test hosts' >&2; exit 2;;
esac
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
export ATOMOS_GUEST_ROOT="$work"
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go test -mod=readonly -tags 'integration release rc2' -c -o "$work/test" .
# The provisioning binary checks both addresses as canonical private IPv4.
"$work/test" -test.run '^TestRC2IssueHostCredentials$'
for role in owner peer; do
  for name in run-id server-chain.crt server.key client-ca.crt client.crt client.key; do
    test -s "$work/$role/$name"
  done
  tar -cf "$work/$role.tar" -C "$work" test -C "$work/$role" .
done
cmp "$work/owner/run-id" "$work/peer/run-id"
if cmp -s "$work/owner/client.key" "$work/peer/client.key"; then exit 1; fi
if [[ "$1" = --prepare ]]; then
  echo "Prepared and verified separate private payloads. No hosts contacted."
  exit
fi
launch() {
  local role=$1 host=$2
  # SSH transports only the selected role's short-lived key material.
  timeout 310s ssh -o BatchMode=yes -o StrictHostKeyChecking=yes -o ConnectTimeout=10 \
    -o ForwardAgent=no -o ClearAllForwardings=yes "$host" "
    set -eu
    umask 077
    d=\$(mktemp -d)
    trap 'rm -rf \"\$d\"' EXIT
    cd \"\$d\"
    tar -xf -
    export ATOMOS_FIXTURE_DIR=\"\$d\" ATOMOS_GUEST=$role
    export ATOMOS_OWNER_IP=$ATOMOS_OWNER_IP ATOMOS_PEER_IP=$ATOMOS_PEER_IP
    timeout 245s ./test -test.run '^TestRC2VirtualHost$' -test.v -test.timeout 220s
  " < "$work/$role.tar" > "$work/$role.log" 2>&1
}
launch owner "$ATOMOS_OWNER_SSH" &
a=$!
launch peer "$ATOMOS_PEER_SSH" &
b=$!
rc=0
wait "$a" || rc=1
wait "$b" || rc=1
for role in owner peer; do
  if ! grep -q '^PASS$' "$work/$role.log" || ! grep "host=$role .*mTLS echoes=1000 balance=41" "$work/$role.log"; then
    tail -20 "$work/$role.log" >&2
    rc=1
  fi
done
exit "$rc"
