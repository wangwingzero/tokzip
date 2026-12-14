#!/bin/sh
# TokZip Server Installer (Linux: systemd & Alpine OpenRC)
# Repository: https://github.com/wangwingzero/tokzip
set -eu

REPO="wangwingzero/tokzip"
VERSION="latest"
LISTEN_ADDR="0.0.0.0:18443"
SAN=""
ALLOWED_DOMAINS=""
UPSTREAM_PROXY=""
LOW_MEM=0
REGEN_CERT=0
INSTALL_DIR="/opt/tokzip"

usage() {
    cat <<'EOF'
Usage: install-server.sh [OPTIONS]

Install or upgrade tokzip-server from GitHub Releases and configure a
systemd or Alpine OpenRC service.

Options:
  --version <tag|latest>       Release tag (e.g. v1.0.0) or latest (default: latest)
  --listen <host:port>         TLS listen address (default: 0.0.0.0:18443)
  --san <ip_or_domain>         TLS certificate SAN IP/DNS (default: 127.0.0.1)
  --allowed-domains <csv>      Comma-separated allowed upstream AI API domains
  --upstream-proxy <host:port> Optional upstream SOCKS5 proxy for the relay
  --low-mem                    Tune for <=192MB RAM (183MiB) hosts (GOMEMLIMIT=68MiB, GOGC=35,
                               -cache-mb 32 -cache-ttl 4h -max-recipes 64 -max-reconstruct 2)
  --install-dir <path>         Installation directory (default: /opt/tokzip)
  --regen-cert                 Force regeneration of server.crt / server.key
  -h, --help                   Show this help message
EOF
}

log() {
    printf '[tokzip-install] %s\n' "$*"
}

die() {
    printf '[tokzip-install] ERROR: %s\n' "$*" >&2
    exit 1
}

validate_safe_arg() {
    _name="$1"
    _val="$2"
    case "$_val" in
        ""|*[[:space:]]*|*[\'\"\`\$\;\|\&\<\>\\]*)
            die "Invalid value for ${_name}: must be non-empty and contain no spaces or shell metacharacters."
            ;;
    esac
}

require_value() {
    if [ "$#" -lt 2 ] || [ -z "$2" ]; then
        die "Option $1 requires a value."
    fi
}

while [ "$#" -gt 0 ]; do
    case "$1" in
        --version)
            require_value "$@"
            VERSION="$2"
            shift 2
            ;;
        --version=*)
            VERSION="${1#--version=}"
            shift
            ;;
        --listen)
            require_value "$@"
            LISTEN_ADDR="$2"
            shift 2
            ;;
        --listen=*)
            LISTEN_ADDR="${1#--listen=}"
            shift
            ;;
        --san)
            require_value "$@"
            SAN="$2"
            shift 2
            ;;
        --san=*)
            SAN="${1#--san=}"
            shift
            ;;
        --allowed-domains)
            require_value "$@"
            ALLOWED_DOMAINS="$2"
            shift 2
            ;;
        --allowed-domains=*)
            ALLOWED_DOMAINS="${1#--allowed-domains=}"
            shift
            ;;
        --upstream-proxy)
            require_value "$@"
            UPSTREAM_PROXY="$2"
            shift 2
            ;;
        --upstream-proxy=*)
            UPSTREAM_PROXY="${1#--upstream-proxy=}"
            shift
            ;;
        --install-dir)
            require_value "$@"
            INSTALL_DIR="$2"
            shift 2
            ;;
        --install-dir=*)
            INSTALL_DIR="${1#--install-dir=}"
            shift
            ;;
        --low-mem)
            LOW_MEM=1
            shift
            ;;
        --regen-cert)
            REGEN_CERT=1
            shift
            ;;
        -h|--help)
            usage
            exit 0
            ;;
        *)
            die "Unknown option: $1 (use --help for usage)"
            ;;
    esac
done

validate_safe_arg "--version" "$VERSION"
validate_safe_arg "--listen" "$LISTEN_ADDR"
validate_safe_arg "--install-dir" "$INSTALL_DIR"
if [ -n "$SAN" ]; then
    validate_safe_arg "--san" "$SAN"
fi
if [ -n "$ALLOWED_DOMAINS" ]; then
    validate_safe_arg "--allowed-domains" "$ALLOWED_DOMAINS"
fi
if [ -n "$UPSTREAM_PROXY" ]; then
    validate_safe_arg "--upstream-proxy" "$UPSTREAM_PROXY"
fi

if [ "$(id -u)" -ne 0 ]; then
    die "Please run as root (e.g. sudo sh install-server.sh ...)."
fi

OS_NAME="$(uname -s)"
if [ "$OS_NAME" != "Linux" ]; then
    die "Unsupported OS: ${OS_NAME}. tokzip-server installer supports Linux only."
fi

RAW_ARCH="$(uname -m)"
case "$RAW_ARCH" in
    x86_64|amd64)
        ARCH="amd64"
        ;;
    aarch64|arm64)
        ARCH="arm64"
        ;;
    *)
        die "Unsupported CPU architecture: ${RAW_ARCH} (supported: amd64, arm64)."
        ;;
esac

if [ -z "$SAN" ]; then
    SAN="127.0.0.1"
    SAN_DEFAULTED=1
else
    SAN_DEFAULTED=0
fi

BIN_NAME="tokzip-server-linux-${ARCH}"
if [ "$VERSION" = "latest" ]; then
    BASE_URL="https://github.com/${REPO}/releases/latest/download"
else
    case "$VERSION" in
        v*) TAG="$VERSION" ;;
        *)  TAG="v${VERSION}" ;;
    esac
    BASE_URL="https://github.com/${REPO}/releases/download/${TAG}"
fi

download_file() {
    _url="$1"
    _dest="$2"
    if command -v curl >/dev/null 2>&1; then
        curl -fsSL --retry 3 --retry-delay 2 -o "$_dest" "$_url"
    elif command -v wget >/dev/null 2>&1; then
        wget -qO "$_dest" "$_url"
    else
        die "Neither curl nor wget is installed. Please install one and retry."
    fi
}

sha256_file() {
    _file="$1"
    if command -v sha256sum >/dev/null 2>&1; then
        sha256sum "$_file" | awk '{print $1}' | tr 'A-F' 'a-f'
    elif command -v openssl >/dev/null 2>&1; then
        openssl dgst -sha256 "$_file" | awk '{print $NF}' | tr 'A-F' 'a-f'
    else
        die "Neither sha256sum nor openssl is available to verify SHA256."
    fi
}

pem_cert_sha256() {
    _crt="$1"
    if command -v openssl >/dev/null 2>&1; then
        openssl x509 -in "$_crt" -noout -fingerprint -sha256 2>/dev/null \
            | sed 's/.*=//;s/://g' | tr 'A-F' 'a-f'
    else
        awk '/BEGIN CERTIFICATE/{flag=1;next}/END CERTIFICATE/{flag=0}flag' "$_crt" \
            | tr -d '\r\n' | base64 -d | sha256sum | awk '{print $1}' | tr 'A-F' 'a-f'
    fi
}

generate_psk_hex() {
    if command -v openssl >/dev/null 2>&1; then
        openssl rand -hex 32
    else
        od -An -tx1 -N32 /dev/urandom | tr -d ' \t\r\n'
    fi
}

TMP_DIR="$(mktemp -d /tmp/tokzip-install.XXXXXX)"
cleanup() {
    rm -rf "$TMP_DIR"
}
trap cleanup EXIT INT TERM

TMP_BIN="${TMP_DIR}/${BIN_NAME}"
TMP_SUMS="${TMP_DIR}/SHA256SUMS.txt"

log "Detected Linux/${ARCH}. Downloading ${BIN_NAME} (${VERSION})..."
download_file "${BASE_URL}/${BIN_NAME}" "$TMP_BIN"
download_file "${BASE_URL}/SHA256SUMS.txt" "$TMP_SUMS"

EXPECTED_SHA="$(awk -v f="$BIN_NAME" '
    {
        gsub(/\r$/, "")
        name = $2
        sub(/^\*/, "", name)
        if (name == f) {
            print tolower($1)
            exit
        }
    }
' "$TMP_SUMS")"

if [ -z "$EXPECTED_SHA" ]; then
    die "Could not find ${BIN_NAME} entry in SHA256SUMS.txt."
fi

ACTUAL_SHA="$(sha256_file "$TMP_BIN")"
if [ "$ACTUAL_SHA" != "$EXPECTED_SHA" ]; then
    die "SHA256 verification failed for ${BIN_NAME}: expected ${EXPECTED_SHA}, got ${ACTUAL_SHA}."
fi
log "SHA256 verified (${ACTUAL_SHA})."

mkdir -p "$INSTALL_DIR"
chmod 700 "$INSTALL_DIR"

BIN_PATH="${INSTALL_DIR}/tokzip-server"
PSK_FILE="${INSTALL_DIR}/psk.key"
CERT_FILE="${INSTALL_DIR}/server.crt"
KEY_FILE="${INSTALL_DIR}/server.key"

cp "$TMP_BIN" "${BIN_PATH}.tmp"
chmod 755 "${BIN_PATH}.tmp"
mv -f "${BIN_PATH}.tmp" "$BIN_PATH"

INSTALLED_VER="$("$BIN_PATH" -version 2>/dev/null || echo "tokzip-server")"
log "Installed binary: ${BIN_PATH} (${INSTALLED_VER})"

if [ -f "$PSK_FILE" ] && [ -s "$PSK_FILE" ]; then
    chmod 600 "$PSK_FILE"
    log "Existing PSK preserved at ${PSK_FILE} (mode 0600)."
else
    PSK_VAL="$(generate_psk_hex)"
    if [ "${#PSK_VAL}" -lt 64 ]; then
        die "Failed to generate 256-bit PSK."
    fi
    (
        umask 077
        printf '%s\n' "$PSK_VAL" > "$PSK_FILE"
    )
    chmod 600 "$PSK_FILE"
    unset PSK_VAL
    log "Generated new 256-bit PSK at ${PSK_FILE} (mode 0600)."
fi

if [ "$REGEN_CERT" -eq 1 ] || [ ! -f "$CERT_FILE" ] || [ ! -f "$KEY_FILE" ]; then
    GEN_OUT="$("$BIN_PATH" -gen-cert -cert "$CERT_FILE" -key "$KEY_FILE" -san "$SAN")"
    CERT_SHA256="$(printf '%s\n' "$GEN_OUT" | sed -n 's/^CERT_SHA256=//p' | head -n 1)"
    chmod 644 "$CERT_FILE"
    chmod 600 "$KEY_FILE"
    log "Generated self-signed TLS 1.3 certificate (SAN=${SAN})."
else
    CERT_SHA256="$(pem_cert_sha256 "$CERT_FILE")"
    log "Existing TLS certificate preserved at ${CERT_FILE} (pass --regen-cert to rotate)."
fi

SERVER_ARGS="-listen ${LISTEN_ADDR} -cert ${CERT_FILE} -key ${KEY_FILE} -psk-file ${PSK_FILE}"
if [ -n "$ALLOWED_DOMAINS" ]; then
    SERVER_ARGS="${SERVER_ARGS} -allowed-domains ${ALLOWED_DOMAINS}"
fi
if [ -n "$UPSTREAM_PROXY" ]; then
    SERVER_ARGS="${SERVER_ARGS} -upstream-proxy ${UPSTREAM_PROXY}"
fi
if [ "$LOW_MEM" -eq 1 ]; then
    SERVER_ARGS="${SERVER_ARGS} -cache-mb 32 -cache-ttl 4h -max-recipes 64 -max-reconstruct 2"
fi

INIT_SYSTEM="none"
if command -v systemctl >/dev/null 2>&1 && [ -d /run/systemd/system ]; then
    INIT_SYSTEM="systemd"
    UNIT_FILE="/etc/systemd/system/tokzip-server.service"
    {
        printf '[Unit]\n'
        printf 'Description=TokZip WAN Deduplication Relay Server\n'
        printf 'After=network-online.target\n'
        printf 'Wants=network-online.target\n\n'
        printf '[Service]\n'
        printf 'Type=simple\n'
        printf 'WorkingDirectory=%s\n' "$INSTALL_DIR"
        if [ "$LOW_MEM" -eq 1 ]; then
            printf 'Environment=GOMEMLIMIT=68MiB\n'
            printf 'Environment=GOGC=35\n'
        fi
        printf 'ExecStart=%s %s\n' "$BIN_PATH" "$SERVER_ARGS"
        printf 'Restart=always\n'
        printf 'RestartSec=3\n'
        printf 'LimitNOFILE=65536\n'
        printf 'NoNewPrivileges=true\n\n'
        printf '[Install]\n'
        printf 'WantedBy=multi-user.target\n'
    } > "$UNIT_FILE"
    chmod 644 "$UNIT_FILE"
    systemctl daemon-reload
    systemctl enable tokzip-server
    systemctl restart tokzip-server
    log "systemd service tokzip-server enabled and started."
elif command -v rc-service >/dev/null 2>&1 && command -v rc-update >/dev/null 2>&1; then
    INIT_SYSTEM="openrc"
    INIT_SCRIPT="/etc/init.d/tokzip-server"
    {
        printf '#!/sbin/openrc-run\n\n'
        printf 'name="tokzip-server"\n'
        printf 'description="TokZip WAN Deduplication Relay Server"\n'
        if [ "$LOW_MEM" -eq 1 ]; then
            printf 'export GOMEMLIMIT="68MiB"\n'
            printf 'export GOGC="35"\n'
        fi
        printf 'command="%s"\n' "$BIN_PATH"
        printf 'command_args="%s"\n' "$SERVER_ARGS"
        if command -v supervise-daemon >/dev/null 2>&1; then
            printf 'supervisor="supervise-daemon"\n'
            printf 'respawn_delay=2\n'
            printf 'respawn_max=0\n'
        else
            printf 'command_background="yes"\n'
        fi
        printf 'pidfile="/run/tokzip-server.pid"\n'
        printf 'output_log="/var/log/tokzip-server.log"\n'
        printf 'error_log="/var/log/tokzip-server.log"\n\n'
        printf 'depend() {\n'
        printf '    need net\n'
        printf '    after firewall\n'
        printf '}\n'
    } > "$INIT_SCRIPT"
    chmod 755 "$INIT_SCRIPT"
    rc-update add tokzip-server default >/dev/null 2>&1 || true
    if rc-service tokzip-server status >/dev/null 2>&1; then
        rc-service tokzip-server restart
    else
        rc-service tokzip-server start
    fi
    log "OpenRC service tokzip-server enabled and started."
else
    log "No systemd or OpenRC detected. Start manually with:"
    if [ "$LOW_MEM" -eq 1 ]; then
        printf '  GOMEMLIMIT=68MiB GOGC=35 %s %s\n' "$BIN_PATH" "$SERVER_ARGS"
    else
        printf '  %s %s\n' "$BIN_PATH" "$SERVER_ARGS"
    fi
fi

printf '\n'
printf '============================================================\n'
printf 'TokZip Server Installation Complete\n'
printf '============================================================\n'
printf 'Version      : %s\n' "$INSTALLED_VER"
printf 'Init System  : %s\n' "$INIT_SYSTEM"
printf 'Listen Addr  : %s\n' "$LISTEN_ADDR"
printf 'Low-Mem Mode : %s\n' "$([ "$LOW_MEM" -eq 1 ] && echo "enabled (GOMEMLIMIT=68MiB, GOGC=35, 32MB cache, 64 recipes)" || echo "disabled (default 256MB cache)")"
printf 'CERT_SHA256  : %s\n' "$CERT_SHA256"
printf 'PSK File     : %s (mode 0600)\n' "$PSK_FILE"
if [ "$SAN_DEFAULTED" -eq 1 ] && [ "${LISTEN_ADDR#127.0.0.1:}" = "$LISTEN_ADDR" ]; then
    printf 'Note         : Default SAN=127.0.0.1 was used. TokZip pins CERT_SHA256 directly;\n'
    printf '               pass --san <YOUR_VPS_IP_OR_DOMAIN> --regen-cert if you want a matching SAN.\n'
fi
printf '\n'
printf 'SECURITY NOTICE:\n'
printf '  Your PSK is stored in %s and intentionally NOT printed here.\n' "$PSK_FILE"
printf '  Read it privately on this host (`cat %s`) to fill `relay_psk` in your local\n' "$PSK_FILE"
printf '  client config.json. NEVER share or paste the PSK in public logs or chats.\n'
printf '============================================================\n'
