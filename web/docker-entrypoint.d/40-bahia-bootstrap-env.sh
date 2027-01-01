#!/bin/sh
set -eu
set -f

SEED_SCRIPT=${BAHIA_BOOTSTRAP_SCRIPT_PATH:-/usr/share/nginx/html/bahia-bootstrap.js}
BOOT_RELAYS=${PUBLIC_BAHIA_BOOTSTRAP_RELAYS:-}
SERVICE_PUBKEYS=${PUBLIC_BAHIA_SERVICE_PUBKEYS:-${PUBLIC_BAHIA_SERVICE_PUBKEY:-}}
SERVICE_ID=${PUBLIC_BAHIA_SERVICE_ID:-}
OPERATOR_ROOT=${PUBLIC_BAHIA_OPERATOR_ROOT_PUBKEY:-}
INVENTORY_IDS=${PUBLIC_BAHIA_ACCEPTED_INVENTORY_IDS:-}
# Optional: publishers trusted for ops widgets (kind 30318). Unset denies all.
WIDGET_PUBKEYS=${PUBLIC_WHEELHOUSE_ALLOWED_PUBKEYS:-}
# Optional: relays asked for the signed-in operator's own profile (kind 0),
# besides the ones their signer names. Unset asks only those.
PROFILE_RELAYS=${PUBLIC_BAHIA_PROFILE_RELAYS:-}

if [ -z "$BOOT_RELAYS" ] || [ -z "$SERVICE_PUBKEYS" ]; then
  echo 'bahia-web bootstrap env missing: PUBLIC_BAHIA_BOOTSTRAP_RELAYS and PUBLIC_BAHIA_SERVICE_PUBKEYS must be set' >&2
  exit 1
fi
if [ -n "$SERVICE_ID" ] || [ -n "$OPERATOR_ROOT" ]; then
  if ! printf '%s\n' "$SERVICE_ID" | grep -Eq '^[A-Za-z0-9._-]+$' ||
     ! printf '%s\n' "$OPERATOR_ROOT" | grep -Eiq '^[0-9a-f]{64}$'; then
    echo 'bahia-web trust epoch requires valid PUBLIC_BAHIA_SERVICE_ID and independent PUBLIC_BAHIA_OPERATOR_ROOT_PUBKEY' >&2
    exit 1
  fi
  case ",$SERVICE_PUBKEYS," in *",$OPERATOR_ROOT,"*)
    echo 'bahia-web operator root must be independent of service pubkeys' >&2; exit 1;; esac
elif [ -n "$INVENTORY_IDS" ]; then
  echo 'bahia-web inventory IDs require a trust epoch service ID and operator root' >&2
  exit 1
fi

seed_array() {
  values=$1
  kind=$2
  case "$values" in ,*|*,|*,,*) echo "bahia-web invalid $kind: empty list entry" >&2; return 1;; esac
  old_ifs=$IFS
  IFS=,
  first=1
  for value in $values; do
    value=${value#"${value%%[![:space:]]*}"}
    value=${value%"${value##*[![:space:]]}"}
    if [ "$(printf '%s' "$value" | tr -d '\r\n')" != "$value" ]; then
      echo "bahia-web invalid $kind: control character" >&2; IFS=$old_ifs; return 1
    fi
    if [ "$kind" = relay ]; then
      if ! printf '%s\n' "$value" | grep -Eq '^wss?://([A-Za-z0-9.-]+|\[[0-9A-Fa-f:]+\])(:[0-9]+)?(/[A-Za-z0-9._~:/?&=%+@#-]*)?$'; then
        echo "bahia-web invalid relay URL: $value" >&2; IFS=$old_ifs; return 1
      fi
    elif ! printf '%s\n' "$value" | grep -Eiq '^[0-9a-f]{64}$'; then
      echo "bahia-web invalid $kind: $value" >&2; IFS=$old_ifs; return 1
    fi
    if [ "$first" -eq 0 ]; then printf ','; fi
    first=0
    printf '"%s"' "$value"
  done
  IFS=$old_ifs
}

# Validate both lists before replacing the existing script, so a failed restart
# cannot leave a partial seed behind.
RELAYS_JSON=$(seed_array "$BOOT_RELAYS" relay)
KEYS_JSON=$(seed_array "$SERVICE_PUBKEYS" "service pubkey")
WIDGETS_JSON=$(seed_array "$WIDGET_PUBKEYS" "widget pubkey")
INVENTORY_JSON=$(seed_array "$INVENTORY_IDS" "inventory event id")
PROFILE_JSON=$(seed_array "$PROFILE_RELAYS" relay)
TEMP_SCRIPT=$(mktemp "${SEED_SCRIPT}.XXXXXX")
trap 'rm -f "$TEMP_SCRIPT"' EXIT
export RELAYS_JSON KEYS_JSON WIDGETS_JSON INVENTORY_JSON PROFILE_JSON SERVICE_ID OPERATOR_ROOT
envsubst "\$RELAYS_JSON \$KEYS_JSON \$WIDGETS_JSON \$INVENTORY_JSON \$PROFILE_JSON \$SERVICE_ID \$OPERATOR_ROOT" > "$TEMP_SCRIPT" <<'TEMPLATE'
window.__BAHIA_BOOTSTRAP__ = {schema:"bahia.bootstrap.v1",relay_urls:[$RELAYS_JSON],service_pubkeys:[$KEYS_JSON],widget_pubkeys:[$WIDGETS_JSON],service_id:"$SERVICE_ID",operator_root_pubkey:"$OPERATOR_ROOT",accepted_inventory_ids:[$INVENTORY_JSON],profile_relay_urls:[$PROFILE_JSON]};
TEMPLATE
# mktemp creates the file for its owner alone. nginx serves it from a worker
# that is not the owner, and the seed holds nothing private.
chmod 0644 "$TEMP_SCRIPT"
mv "$TEMP_SCRIPT" "$SEED_SCRIPT"
