#!/bin/bash
# Keys of the lobby TLS port. ECDSA P-256, needs openssl. Clients pin the CA keys;
# a new server key needs no client release.
#   gen-lobby-tls-key.sh ca <dir>                 the CA and the backup CA (ca, backup-ca); prints their pins
#   gen-lobby-tls-key.sh server <dir> <ca> <out>  a server key signed by <dir>/<ca>.key: <out>.key, and
#                                                 <out>.crt = the server certificate + the CA certificate
#                                                 (GDXSV_LOBBY_TLS_KEY, GDXSV_LOBBY_TLS_CERT)
#   gen-lobby-tls-key.sh pin <pem>...             the pin of each certificate in each PEM file
# CA keys are written encrypted (openssl asks for the pass phrase) and belong off the server;
# TLS_KEYS_NOPASS=1 writes them plain, for tests only.

set -euo pipefail

export MSYS2_ARG_CONV_EXCL='/CN='

pin_one() {
  openssl x509 -noout -pubkey | openssl pkey -pubin -outform der | openssl dgst -sha256 -r | cut -d' ' -f1
}

pin() {
  local f d n i
  for f in "$@"; do
    d=$(mktemp -d)
    n=$(awk -v d="$d" '/BEGIN CERT/{n++} n{print > (d "/" n ".pem")} END{print n+0}' "$f")
    for ((i = 1; i <= n; i++)); do
      echo "$(pin_one < "$d/$i.pem") $(openssl x509 -noout -subject < "$d/$i.pem")"
    done
    rm -r "$d"
  done
}

# The system openssl.cnf may add extensions of its own (a second basicConstraints makes the
# certificate invalid), so every request uses this one.
cnf() {
  cat > "$1" <<'EOS'
[req]
distinguished_name = dn
prompt = no
[dn]
[ca]
basicConstraints = critical,CA:true
keyUsage = critical,keyCertSign
subjectKeyIdentifier = hash
[server]
basicConstraints = critical,CA:false
keyUsage = critical,digitalSignature
extendedKeyUsage = serverAuth
authorityKeyIdentifier = keyid
subjectAltName = DNS:lbs.gdxsv.net
EOS
}

cipher=(-aes-256-cbc)
[[ ${TLS_KEYS_NOPASS:-} == 1 ]] && cipher=()

case "${1:-}" in
ca)
  dir=$2
  for name in ca backup-ca; do
    [[ -e $dir/$name.key ]] && { echo "$dir/$name.key exists" >&2; exit 1; }
  done
  mkdir -p "$dir"
  tmp=$(mktemp -d "$dir/tmp.XXXXXX")
  cnf "$tmp/cnf"
  for name in ca backup-ca; do
    openssl genpkey -algorithm EC -pkeyopt ec_paramgen_curve:P-256 "${cipher[@]}" -out "$dir/$name.key"
    openssl req -new -x509 -config "$tmp/cnf" -extensions ca -key "$dir/$name.key" \
      -subj "/CN=gdxsv lobby $name" -days 36500 -out "$dir/$name.crt"
  done
  rm -r "$tmp"
  pin "$dir/ca.crt" "$dir/backup-ca.crt"
  ;;
server)
  dir=$2 ca=$3 out=$4
  [[ -e $out.key ]] && { echo "$out.key exists" >&2; exit 1; }
  (umask 077 && openssl genpkey -algorithm EC -pkeyopt ec_paramgen_curve:P-256 -out "$out.key")
  tmp=$(mktemp -d "$out.XXXXXX")
  cnf "$tmp/cnf"
  openssl req -new -config "$tmp/cnf" -key "$out.key" -subj "/CN=lbs.gdxsv.net" -out "$tmp/server.csr"
  openssl x509 -req -in "$tmp/server.csr" -CA "$dir/$ca.crt" -CAkey "$dir/$ca.key" \
    -CAcreateserial -CAserial "$tmp/serial" -days 36500 -extfile "$tmp/cnf" -extensions server \
    -out "$tmp/server.crt"
  cat "$tmp/server.crt" "$dir/$ca.crt" > "$out.crt"
  rm -r "$tmp"
  pin "$out.crt"
  ;;
pin)
  shift
  pin "$@"
  ;;
*)
  sed -n '2,10p' "$0" >&2
  exit 1
  ;;
esac
