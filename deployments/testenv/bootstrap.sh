#!/usr/bin/env bash
set -euo pipefail
umask 077

fail() { printf 'bootstrap: %s\n' "$1" >&2; exit 1; }

public_key= script_sha= fingerprint= floor= domain= candidate= verify_only=false
while (($#)); do
    case "$1" in
        --public-key) public_key=${2:?}; shift 2 ;;
        --bootstrap-sha256) script_sha=${2:?}; shift 2 ;;
        --key-fingerprint) fingerprint=${2:?}; shift 2 ;;
        --floor) floor=${2:?}; shift 2 ;;
        --domain) domain=${2:?}; shift 2 ;;
        --candidate) candidate=${2:?}; shift 2 ;;
        --verify-only) verify_only=true; shift ;;
        *) fail invalid_argument ;;
    esac
done

# Compare decimal components without shell integer overflow or a locale-dependent sort.
export LC_ALL=C
stable='^v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$'
rc="${stable%$}-rc(0|[1-9][0-9]*)$"
at_least() {
    local -a lhs rhs
    IFS=. read -r -a lhs <<< "${1#v}"
    IFS=. read -r -a rhs <<< "${2#v}"
    local i
    for i in 0 1 2; do
        ((${#lhs[i]} < ${#rhs[i]})) && return 1
        ((${#lhs[i]} > ${#rhs[i]})) && return 0
        [[ "${lhs[i]}" < "${rhs[i]}" ]] && return 1
        [[ "${lhs[i]}" > "${rhs[i]}" ]] && return 0
    done
    return 0
}

[[ "$domain" =~ ^[a-z0-9]+([.-][a-z0-9]+)+$ && "$floor" =~ $stable ]] || fail invalid_configuration
[[ -z "$candidate" || "$candidate" =~ $rc ]] || fail invalid_configuration
[[ "$script_sha" =~ ^[a-f0-9]{64}$ && "$fingerprint" =~ ^[a-f0-9]{64}$ ]] || fail invalid_trust_root
actual=$(sha256sum -- "${BASH_SOURCE[0]}")
[[ "${actual%% *}" == "$script_sha" ]] || fail bootstrap_sha256_mismatch
actual=$(openssl pkey -pubin -in "$public_key" -outform DER | sha256sum)
[[ "${actual%% *}" == "$fingerprint" ]] || fail key_fingerprint_mismatch

if ! "$verify_only"; then
    [[ "$EUID" == 0 && "$(uname -m)" == x86_64 ]] || fail requires_root_on_amd64
    awk 'NF && $1 !~ /^#/ {n++} END {exit n != 1}' /root/.ssh/authorized_keys || fail unexpected_ssh_keys
    apt-get -o DPkg::Lock::Timeout=600 update >&2
    DEBIAN_FRONTEND=noninteractive apt-get -o DPkg::Lock::Timeout=600 install -y nginx docker.io jq curl openssl iptables >&2
fi

work=$(mktemp -d)
trap 'rm -rf -- "$work"' EXIT
curl_cmd=${CURL:-curl}
api=https://api.github.com/repos/lumenlanai/kite/releases/latest
release_base=https://github.com/lumenlanai/kite/releases/download
asset=kite-server-linux-amd64.tar.gz
download() {
    "$curl_cmd" --silent --show-error --fail --location --proto '=https' --proto-redir '=https' \
        --max-time 180 --max-filesize "$3" -o "$2" "$1" || fail download_failed
    [[ "$(stat -c %s -- "$2")" -le "$3" ]] || fail download_failed
}
allow=()
if [[ -n "$candidate" ]]; then
    # Take exactly the named candidate, never whatever is newest.
    download "${api%/latest}/tags/$candidate" "$work/latest.json" 1048576
    tag=$(jq -er --arg tag "$candidate" 'select(.draft == false) | .tag_name | select(. == $tag)' "$work/latest.json") || fail not_published
    allow=(--allow-candidate)
else
    download "$api" "$work/latest.json" 1048576
    tag=$(jq -er 'select(.draft == false and .prerelease == false) | .tag_name | strings' "$work/latest.json") || fail not_stable
fi
# The path must be safe before it can be used to fetch the signed manifest.
[[ "$tag" =~ ^[[:alnum:]._-]+$ && "$tag" != . && "$tag" != .. ]] || fail not_stable
download "$release_base/$tag/manifest.json" "$work/manifest.json" 1048576
download "$release_base/$tag/manifest.json.sig" "$work/manifest.json.sig" 65536

openssl pkeyutl -verify -pubin -inkey "$public_key" -rawin -in "$work/manifest.json" \
    -sigfile "$work/manifest.json.sig" >/dev/null 2>&1 || fail sig_mismatch
jq -e --arg tag "$tag" '.version == $tag' "$work/manifest.json" >/dev/null || fail version_mismatch
if [[ -n "$candidate" ]]; then
    # A candidate sorts before its own release, so its base must be above the floor.
    base=${tag%-rc*}
    [[ "$base" != "$floor" ]] && at_least "$base" "$floor" || fail below_floor
else
    [[ "$tag" =~ $stable ]] || fail not_stable
    at_least "$tag" "$floor" || fail below_floor
fi
expected=$(jq -er --arg asset "$asset" '.artifacts[$asset] | select(type == "string" and test("^[a-f0-9]{64}$"))' "$work/manifest.json") || fail asset_missing
download "$release_base/$tag/$asset" "$work/$asset" 268435456
actual=$(sha256sum -- "$work/$asset")
[[ "${actual%% *}" == "$expected" ]] || fail asset_mismatch

install -d "$work/release"
tar -xzf "$work/$asset" --no-same-owner --no-same-permissions -C "$work/release" || fail stage_failed
relay="$work/release/kite-relay"
[[ -f "$relay" && ! -L "$relay" && -x "$relay" ]] || fail stage_failed
"$relay" release admit -tag "$tag" -floor "$floor" "${allow[@]}" || fail below_floor
"$relay" release verify -dist "$work" -tag "$tag" -asset "$asset" || fail verify_failed
if "$verify_only"; then
    printf '%s\n' "$tag"
    exit 0
fi

cd "$work/release/deployments/testenv"
# Shell patterns and configuration are part of the verified distribution.
export KITE_TESTENV_DOMAIN="$domain"
config=/etc/kite-testenv
data=/var/lib/kite-testenv
getent passwd kite-relay >/dev/null || useradd --system -d /var/lib/kite-relay -s /usr/sbin/nologin kite-relay
getent passwd kite-agent >/dev/null || useradd --create-home --shell /bin/bash kite-agent
for group in sudo adm docker; do
    if id -nG kite-agent | tr ' ' '\n' | grep -Fxq "$group"; then fail unexpected_kite_agent_group; fi
done
agent_home=$(getent passwd kite-agent | cut -d: -f6)

install -d -m 0755 "$config" "$data" "$data/public" /etc/nginx/kite-testenv /etc/nginx/certs
install -d -m 0700 "$data"/{state,private,backup,staging} "$config/mysql"
install -d -m 0750 "$data/mysql"
install -d -m 0700 -o kite-relay -g kite-relay /var/lib/kite-relay /var/lib/kite-relay/keys /var/lib/kite-relay/addons
if [[ ! -e "$data/private/relay.log" ]]; then
    install -m 0600 -o kite-relay -g kite-relay /dev/null "$data/private/relay.log"
fi
for key in encryption secret-hmac; do
    path="/var/lib/kite-relay/keys/$key"
    if [[ ! -s "$path" ]]; then
        openssl rand -base64 32 > "$path.new"
        chown kite-relay:kite-relay "$path.new"
        mv -T "$path.new" "$path"
    fi
done
if [[ ! -s "$config/mysql/root-password" ]]; then
    openssl rand -hex 32 > "$config/mysql/root-password.new"
    mv -T "$config/mysql/root-password.new" "$config/mysql/root-password"
fi
if [[ ! -s /var/lib/kite-relay/keys/mysql-password ]]; then
    openssl rand -hex 32 > /var/lib/kite-relay/keys/mysql-password.new
    chown kite-relay:kite-relay /var/lib/kite-relay/keys/mysql-password.new
    mv -T /var/lib/kite-relay/keys/mysql-password.new /var/lib/kite-relay/keys/mysql-password
fi
install -m 0600 /var/lib/kite-relay/keys/mysql-password "$config/mysql/relay-password"
{
    printf '[client]\nuser=root\npassword='
    cat "$config/mysql/root-password"
} > "$config/mysql/client.cnf.new"
mv -T "$config/mysql/client.cnf.new" "$config/mysql/client.cnf"
# 999 is the uid of the mysql user inside the mysql:8.0.13 image; its entrypoint
# drops to that user before reading MYSQL_*_PASSWORD_FILE.
mysql_uid=999
chown "$mysql_uid:$mysql_uid" "$config/mysql" "$config/mysql/root-password" "$config/mysql/relay-password"

if [[ ! -e "$config/relay.env" ]]; then
    cat > "$config/relay.env.new" <<ENV
KITE_RELAY_EDITION=solo
KITE_RELAY_ADDR=127.0.0.1:8789
KITE_RELAY_WEB_ORIGINS=https://$domain
KITE_RELAY_WEB_APP_BASE_URL=https://$domain
KITE_RELAY_INSTALL_BASE_URL=https://$domain
KITE_RELAY_TRUSTED_PROXIES=127.0.0.1
KITE_RELAY_OP_PASSWORD_REQUIRED=true
KITE_RELAY_SOLO_SIGNING_KEY_FILE=/var/lib/kite-relay/solo-signing-key.pem
KITE_RELAY_ENCRYPTION_KEY_FILE=/var/lib/kite-relay/keys/encryption
KITE_RELAY_SECRET_HMAC_KEY_FILE=/var/lib/kite-relay/keys/secret-hmac
KITE_RELAY_DB_PASSWORD_FILE=/var/lib/kite-relay/keys/mysql-password
KITE_RELAY_DB_DSN=kite@tcp(127.0.0.1:3306)/kite?charset=utf8mb4&parseTime=true&loc=UTC
KITE_RELAY_DAEMON_RELEASE_BASE=https://github.com/lumenlanai/kite/releases
KITE_RELAY_DAEMON_AUTOUPDATE=1
KITE_ADDON_INDEX_URL=https://plugins.lumenlan.com/v1/index.json
KITE_ADDON_DIR=/var/lib/kite-relay/addons
GIN_MODE=release
ENV
    mv -T "$config/relay.env.new" "$config/relay.env"
fi
printf '%s\n' "$domain" > "$config/domain"
[[ -z "$candidate" ]] || printf '%s\n' "$candidate" > "$config/candidate"

if [[ ! -s /etc/nginx/certs/web.key ]]; then
    openssl genpkey -algorithm RSA -pkeyopt rsa_keygen_bits:2048 -out /etc/nginx/certs/web.key.new 2>/dev/null
    mv -T /etc/nginx/certs/web.key.new /etc/nginx/certs/web.key
fi
openssl req -new -key /etc/nginx/certs/web.key -subj "/CN=$domain" \
    -addext "subjectAltName=DNS:$domain" -out /etc/nginx/certs/origin.csr
if [[ ! -s /etc/nginx/certs/web.pem ]]; then
    openssl x509 -req -days 7 -copy_extensions copy -in /etc/nginx/certs/origin.csr \
        -signkey /etc/nginx/certs/web.key -out /etc/nginx/certs/web.pem.new 2>/dev/null
    mv -T /etc/nginx/certs/web.pem.new /etc/nginx/certs/web.pem
fi
install -m 0644 cloudflare-aop-ca.pem /etc/nginx/kite-testenv/
jq -er 'select(.success == true) | .result.ipv4_cidrs[] | select(test("^[0-9.]+/[0-9]+$")) |
    "set_real_ip_from \(.);"' cloudflare-ips.json > /etc/nginx/kite-testenv/cloudflare-real-ip.conf
install -m 0644 nginx/00-kite-testenv.conf /etc/nginx/conf.d/
sed "s/@DOMAIN@/$domain/g" nginx/server-extra.conf.tmpl > /etc/nginx/kite-testenv/server-extra.conf
if [[ ! -e /etc/nginx/kite-testenv/aop.conf ]]; then
    printf 'ssl_verify_client off;\n' > /etc/nginx/kite-testenv/aop.conf
fi
rm -f /etc/nginx/sites-enabled/default

install -d -m 0755 /etc/ssh/sshd_config.d
printf 'PasswordAuthentication no\nKbdInteractiveAuthentication no\n' > /etc/ssh/sshd_config.d/00-kite-testenv.conf
sshd -t
sshd -T | awk '$1=="passwordauthentication" && $2=="no" {ok=1} END {exit !ok}'
systemctl reload ssh.service

install -m 0644 systemd/*.service systemd/*.timer /etc/systemd/system/
agent_unit="/etc/systemd/system/user@$(id -u kite-agent).service.d"
install -d -m 0755 "$agent_unit"
cat > "$agent_unit/kite-testenv-guard.conf" <<'UNIT'
[Unit]
Requires=kite-testenv-guard.service
After=kite-testenv-guard.service
UNIT
systemctl daemon-reload
systemctl enable kite-testenv-mysql.service kite-testenv-guard.service kite-testenv-recover.service kite-relay.service
systemctl start kite-testenv-mysql.service
for ((i=0; i<120; i++)); do
    if docker exec kite-testenv-mysql mysql --defaults-extra-file=/run/kite-testenv/client.cnf \
        --protocol=tcp -h 127.0.0.1 -Nse 'SELECT 1 FROM information_schema.SCHEMATA WHERE SCHEMA_NAME="kite"' | grep -qx 1; then
        break
    fi
    ((i < 119)) || fail mysql_not_ready
    sleep 1
done
if [[ ! -e "$data/state/floor" ]]; then
    printf '%s\n' "$floor" > "$data/state/floor.new"
    mv -T "$data/state/floor.new" "$data/state/floor"
fi
if [[ ! -s "$data/state/installed" ]]; then
    "$work/release/deployments/testenv/kite-testenv-pull" --initial-install "$tag" "$work"
fi

systemctl start kite-testenv-guard.service
install -d -m 0700 -o kite-agent -g kite-agent "$agent_home/.config" "$agent_home/.config/kite"
printf 'KITE_DAEMON_CRED_STORE=file\n' > "$work/daemon.env"
install -m 0600 -o kite-agent -g kite-agent "$work/daemon.env" "$agent_home/.config/kite/daemon.env"
loginctl enable-linger kite-agent

nginx -t
systemctl start nginx.service kite-relay.service
nginx -s reload
systemctl enable --now kite-testenv-pull.timer kite-testenv-spotwatch.timer
cat /etc/nginx/certs/origin.csr
