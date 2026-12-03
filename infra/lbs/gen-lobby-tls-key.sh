#!/bin/bash
# Creates the lobby TLS key and a self-signed certificate. Clients check the
# key pin printed here, not the certificate chain, so the key must outlive the
# clients that carry its pin: keep it, and renew the certificate with the same key.
#   gen-lobby-tls-key.sh <dir>          new key + certificate
#   gen-lobby-tls-key.sh <dir> renew    new certificate for the existing key

set -eu

readonly DIR=${1:?dir}
readonly KEY=$DIR/lobby-tls.key
readonly CRT=$DIR/lobby-tls.crt

mkdir -p "$DIR"
if [[ ${2:-} != renew ]]; then
  if [[ -e $KEY ]]; then
    echo "$KEY exists; pass renew to keep it" >&2
    exit 1
  fi
  (umask 077 && openssl ecparam -name prime256v1 -genkey -noout -out "$KEY")
fi
openssl req -new -x509 -key "$KEY" -out "$CRT" -days 7300 -subj "/CN=lbs.gdxsv.net" -addext "subjectAltName=DNS:lbs.gdxsv.net"

echo "pin (sha256 of the SubjectPublicKeyInfo, hex):"
openssl pkey -in "$KEY" -pubout -outform DER | openssl dgst -sha256 -hex | awk '{print $NF}'
