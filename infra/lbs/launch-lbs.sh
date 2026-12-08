#!/bin/bash

set -eux

cd $(dirname "$0")

readonly LATEST_TAG=$(curl -sL https://api.github.com/repos/inada-s/gdxsv/releases/latest | jq -r '.tag_name')
readonly DOWNLOAD_URL=$(curl -sL https://api.github.com/repos/inada-s/gdxsv/releases/latest | jq -r '.assets[].browser_download_url')
readonly GDXSV_BIN=$LATEST_TAG/bin/gdxsv

export GDXSV_LOBBY_PUBLIC_ADDR="lbs.gdxsv.net:9876"
export GDXSV_LOBBY_ADDR=":9876"
export GDXSV_LOBBY_HTTP_ADDR=":9880"
if [[ -f /etc/gdxsv/tls/server.key ]]; then
  export GDXSV_LOBBY_TLS_ADDR=":9886"
  export GDXSV_LOBBY_TLS_CERT="/etc/gdxsv/tls/server.crt"
  export GDXSV_LOBBY_TLS_KEY="/etc/gdxsv/tls/server.key"
fi
export GDXSV_BATTLE_PUBLIC_ADDR="153.121.44.150:9877"
export GDXSV_BATTLE_ADDR=":9877"
export GDXSV_RELAY_PUBLIC_ADDR="153.121.44.150:9879"
export GDXSV_RELAY_ADDR=":9879"
# The VPS's own stable IPv6 address, not a temporary one.
readonly IPV6=$(ip -6 -o addr show scope global | grep -v -e temporary -e deprecated | awk '{print $4}' | cut -d/ -f1 | head -n1)
if [[ -n $IPV6 ]]; then
  export GDXSV_RELAY_PUBLIC_ADDR6="[$IPV6]:9879"
fi
export GDXSV_DB_NAME="gdxsv.db"
export GDXSV_GCP_PROJECT_ID="gdxsv-274515"
export GDXSV_GCP_KEY_PATH="/etc/google/auth/application_default_credentials.json"
export GDXSV_GCE_ONDEMAND="true"
export GDXSV_REPLAY_BUCKET="gdxsv"

if [[ ! -d $LATEST_TAG/bin ]]; then
  echo "Downloading latest version..."
  mkdir -p "$LATEST_TAG"
  pushd "$LATEST_TAG"
    wget "$DOWNLOAD_URL"
    tar xzvf bin.tgz && rm bin.tgz
  popd
  "$GDXSV_BIN" -prodlog migratedb >> /var/log/gdxsv-lbs.log 2>&1
fi

exec "$GDXSV_BIN" -prodlog -cprof=2 lbs >> /var/log/gdxsv-lbs.log 2>&1
