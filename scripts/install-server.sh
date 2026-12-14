#!/bin/sh
# TokZip Server Installer (Linux: systemd & Alpine OpenRC)
# Repository: https://github.com/wangwingzero/tokzip
set -eu

REPO="wangwingzero/tokzip"
VERSION="latest"
LISTEN_ADDR=""
SAN=""
ALLOWED_DOMAINS=""
UPSTREAM_PROXY=""
PROFILE=""
MEM_LIMIT=""
REGEN_CERT=0
INSTALL_DIR=""
PROC_DIR="/proc"
CGROUP_DIR="/sys/fs/cgroup"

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
  --micro                      128 MiB: 32MiB Go limit, 8 MiB cache, 8 MiB inner, no downlink gzip
  --low-mem                    192 MiB: 68MiB Go limit, 32 MiB cache, 24 MiB inner
  --install-dir <path>         Installation directory (default: /opt/tokzip)
  --regen-cert                 Force regeneration of server.crt / server.key
  -h, --help                   Show this help message

Fresh installs auto-select micro at <=160 MiB or low-mem at <=224 MiB.
Both use one Go CPU and one reconstruction slot. Upgrades preserve existing
service arguments and profile unless explicitly overridden. Re-pass --low-mem
to update the limits of a legacy low-memory installation. Upgrades leave
inactive services stopped and preserve boot enablement.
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
            validate_safe_arg "--listen" "$LISTEN_ADDR"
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
            validate_safe_arg "--install-dir" "$INSTALL_DIR"
            shift
            ;;
        --micro|--low-mem)
            if [ -n "$PROFILE" ] && [ "$PROFILE" != "${1#--}" ]; then
                die "Choose only one of --micro and --low-mem."
            fi
            PROFILE="${1#--}"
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

memory_limits() {
    if [ -r "$PROC_DIR/meminfo" ]; then
        awk '/^MemTotal:/ {printf "%.0f\n", $2 * 1024}' "$PROC_DIR/meminfo"
    fi
    for limit in "$CGROUP_DIR/memory.max" "$CGROUP_DIR/memory/memory.limit_in_bytes" "$CGROUP_DIR/memory.limit_in_bytes"; do
        if [ -r "$limit" ]; then cat "$limit"; fi
    done
    if [ ! -r "$PROC_DIR/self/cgroup" ]; then return; fi
    while IFS=: read -r hierarchy controllers group; do
        case ",$controllers," in
            ,,) root="$CGROUP_DIR"; filename=memory.max ;;
            *,memory,*) root="$CGROUP_DIR/memory"; filename=memory.limit_in_bytes ;;
            *) continue ;;
        esac
        case "$group/" in */../*) continue ;; /*) ;; *) continue ;; esac
        while [ -n "$group" ] && [ "$group" != / ]; do
            if [ -r "$root$group/$filename" ]; then cat "$root$group/$filename"; fi
            group="${group%/*}"
        done
    done < "$PROC_DIR/self/cgroup"
}

detect_profile() {
    memory_limits | awk '
        /^[0-9]+$/ && $1 > 0 && (!least || $1 < least) { least = $1 }
        END {
            if (least && least <= 160 * 1048576) print "micro"
            else if (least && least <= 224 * 1048576) print "low-mem"
            else print "standard"
        }'
}

remove_options() {
    SERVER_ARGS="$(printf '%s\n' "$SERVER_ARGS" | awk -v options=" $1 " '{
        for (pos = 1; pos <= NF; pos++) {
            name = $pos
            sub(/=.*/, "", name)
            if (index(options, " " name " ")) {
                if ($pos == name && name != "-no-downlink-gzip") pos++
                continue
            }
            printf "%s%s", separator, $pos
            separator = " "
        }
    }')"
}

INIT_SYSTEM=none
SERVICE_FILE=""
if command -v systemctl >/dev/null 2>&1 && [ -d /run/systemd/system ]; then
    INIT_SYSTEM=systemd
    SERVICE_FILE="/etc/systemd/system/tokzip-server.service"
elif command -v rc-service >/dev/null 2>&1; then
    command -v rc-update >/dev/null 2>&1 || die "OpenRC rc-update is required to enable tokzip-server."
    INIT_SYSTEM=openrc
    SERVICE_FILE="/etc/init.d/tokzip-server"
fi

SERVER_ARGS=""
PREVIOUS_ARGS=""
if [ -f "$SERVICE_FILE" ]; then
    if [ "$INIT_SYSTEM" = systemd ]; then
        previous="$(sed -n 's/^ExecStart=//p' "$SERVICE_FILE")"
        previous_bin="${previous%% *}"
        SERVER_ARGS="${previous#* }"
    else
        previous_bin="$(sed -n 's/^command="\([^"]*\)"$/\1/p' "$SERVICE_FILE")"
        SERVER_ARGS="$(sed -n 's/^command_args="\([^"]*\)"$/\1/p' "$SERVICE_FILE")"
    fi
    case "$previous_bin" in
        /*/tokzip-server) previous_dir="${previous_bin%/*}" ;;
        *) die "Unrecognized service command in ${SERVICE_FILE}; refusing to overwrite it." ;;
    esac
    if [ -n "$INSTALL_DIR" ] && [ "${INSTALL_DIR%/}" != "$previous_dir" ]; then
        die "Existing service uses ${previous_dir}; migrate it manually before changing --install-dir."
    fi
    INSTALL_DIR="$previous_dir"
    PREVIOUS_ARGS="$SERVER_ARGS"
    case " $SERVER_ARGS " in
        *" -cert $INSTALL_DIR/server.crt "*"-key $INSTALL_DIR/server.key "*"-psk-file $INSTALL_DIR/psk.key "*) ;;
        *) die "Unrecognized service arguments in ${SERVICE_FILE}; refusing to overwrite them." ;;
    esac
    if [ -z "$LISTEN_ADDR" ]; then
        LISTEN_ADDR="$(printf '%s\n' "$SERVER_ARGS" | awk '{for (pos=1; pos<NF; pos++) if ($pos=="-listen") print $(pos+1)}')"
    else
        remove_options "-listen"
        SERVER_ARGS="-listen ${LISTEN_ADDR} ${SERVER_ARGS}"
    fi
    PROFILE="${PROFILE:-preserved}"
else
    INSTALL_DIR="${INSTALL_DIR:-/opt/tokzip}"
    LISTEN_ADDR="${LISTEN_ADDR:-0.0.0.0:18443}"
    if [ -z "$PROFILE" ]; then PROFILE="$(detect_profile)"; fi
fi
validate_safe_arg "--listen" "$LISTEN_ADDR"
validate_safe_arg "--install-dir" "$INSTALL_DIR"
case "$INSTALL_DIR" in /*) ;; *) die "--install-dir must be an absolute path." ;; esac
LISTEN_PORT="${LISTEN_ADDR##*:}"
case "$LISTEN_PORT" in ''|*[!0-9]*) die "Invalid listen port." ;; esac
if [ "$LISTEN_ADDR" = "$LISTEN_PORT" ] || ! [ "$LISTEN_PORT" -ge 1 ] || ! [ "$LISTEN_PORT" -le 65535 ]; then
    die "Expected --listen host:port with a port between 1 and 65535."
fi

BIN_PATH="${INSTALL_DIR}/tokzip-server"
PSK_FILE="${INSTALL_DIR}/psk.key"
CERT_FILE="${INSTALL_DIR}/server.crt"
KEY_FILE="${INSTALL_DIR}/server.key"
if [ -z "$SERVER_ARGS" ]; then
    SERVER_ARGS="-listen ${LISTEN_ADDR} -cert ${CERT_FILE} -key ${KEY_FILE} -psk-file ${PSK_FILE}"
fi
if [ -n "$ALLOWED_DOMAINS" ]; then
    remove_options "-allowed-domains"
    SERVER_ARGS="${SERVER_ARGS} -allowed-domains ${ALLOWED_DOMAINS}"
fi
if [ -n "$UPSTREAM_PROXY" ]; then
    remove_options "-upstream-proxy"
    SERVER_ARGS="${SERVER_ARGS} -upstream-proxy ${UPSTREAM_PROXY}"
fi
if [ "$PROFILE" = micro ] || [ "$PROFILE" = low-mem ]; then
    remove_options "-cache-mb -cache-ttl -max-recipes -max-reconstruct -max-inner-mb -no-downlink-gzip"
    if [ "$PROFILE" = micro ]; then
        MEM_LIMIT=32MiB
        GC_PERCENT=50
        SERVER_ARGS="${SERVER_ARGS} -cache-mb 8 -cache-ttl 4h -max-recipes 16 -max-reconstruct 1 -max-inner-mb 8 -no-downlink-gzip"
    else
        MEM_LIMIT=68MiB
        GC_PERCENT=35
        SERVER_ARGS="${SERVER_ARGS} -cache-mb 32 -cache-ttl 4h -max-recipes 64 -max-reconstruct 1 -max-inner-mb 24"
    fi
fi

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

service_active() {
    if [ "$INIT_SYSTEM" = systemd ]; then
        systemctl is-active --quiet tokzip-server
    else
        rc-service tokzip-server status >/dev/null 2>&1
    fi
}

restart_service() {
    if [ "$INIT_SYSTEM" = systemd ]; then
        systemctl restart tokzip-server
    else
        rc-service tokzip-server restart
    fi
}

restore_service() {
    if [ "$INIT_SYSTEM" = systemd ] && ! systemctl daemon-reload; then
        log "Rollback daemon-reload failed. No restart attempted; reload the restored unit manually and verify service status." >&2
        return
    fi
    if [ "$PREVIOUS_STATE" = running ] && [ "$RESTART_ATTEMPTED" -eq 1 ]; then
        if restart_service; then
            log "Restart requested with restored files; verify service status and listener before retrying." >&2
        else
            log "Rollback restart failed; check logs and restore the previous service manually." >&2
        fi
    else
        log "Rollback did not start or stop the service; verify service status before retrying." >&2
    fi
}

TMP_DIR="$(mktemp -d /tmp/tokzip-install.XXXXXX)"
STAGE=""
COMMITTED=0
PREVIOUS_STATE=new
RESTART_ATTEMPTED=0
cleanup() {
    if [ -n "$STAGE" ]; then
        if [ "$COMMITTED" -eq 0 ] && [ -f "$STAGE/previous" ]; then
            mv -f "$STAGE/previous" "$BIN_PATH"
            if [ -f "$STAGE/service" ]; then cp -p "$STAGE/service" "$SERVICE_FILE"; fi
            if [ -f "$STAGE/server.crt" ]; then cp -p "$STAGE/server.crt" "$CERT_FILE"; fi
            if [ -f "$STAGE/server.key" ]; then cp -p "$STAGE/server.key" "$KEY_FILE"; fi
            log "Previous installation files restored."
            if [ -f "$STAGE/service" ]; then restore_service; fi
        fi
        rm -rf "$STAGE"
    fi
    rm -rf "$TMP_DIR"
}
trap cleanup EXIT
trap 'exit 1' INT TERM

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

STAGE="$(mktemp -d "$INSTALL_DIR/.tokzip-install.XXXXXX")"
cp "$TMP_BIN" "$STAGE/candidate"
chmod 755 "$STAGE/candidate"
INSTALLED_VER="$("$STAGE/candidate" -version 2>/dev/null)" || die "Cannot run downloaded server; existing installation unchanged."
for option in -max-inner-mb -no-downlink-gzip; do
    case " $SERVER_ARGS " in
        *" $option "*|*" $option="*)
            if ! "$STAGE/candidate" -h 2>&1 | grep -Eq "^[[:space:]]*${option}([[:space:]]|$)"; then
                die "${INSTALLED_VER} does not support ${option}. Choose a compatible release; existing installation unchanged."
            fi
            ;;
    esac
done
if [ -f "$SERVICE_FILE" ]; then
    if service_active; then
        PREVIOUS_STATE=running
    elif [ "$?" -eq 3 ]; then
        PREVIOUS_STATE=inactive
    else
        die "Cannot determine current service state; existing installation unchanged."
    fi
fi
chmod 700 "$INSTALL_DIR"
if [ -f "$BIN_PATH" ]; then
    if [ -f "$SERVICE_FILE" ]; then cp -p "$SERVICE_FILE" "$STAGE/service"; fi
    if [ -f "$CERT_FILE" ]; then cp -p "$CERT_FILE" "$STAGE/server.crt"; fi
    if [ -f "$KEY_FILE" ]; then cp -p "$KEY_FILE" "$STAGE/server.key"; fi
    cp -p "$BIN_PATH" "$STAGE/backup"
    mv "$STAGE/backup" "$STAGE/previous"
fi
mv -f "$STAGE/candidate" "$BIN_PATH"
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

profile_env() {
    if [ -z "${MEM_LIMIT:-}" ]; then return; fi
    if [ "$INIT_SYSTEM" = systemd ]; then
        printf 'Environment=GOMEMLIMIT=%s\nEnvironment=GOGC=%s\nEnvironment=GOMAXPROCS=1\n' "$MEM_LIMIT" "$GC_PERCENT"
    else
        printf 'export GOMEMLIMIT="%s"\nexport GOGC="%s"\nexport GOMAXPROCS="1"\n' "$MEM_LIMIT" "$GC_PERCENT"
    fi
}

render_service() {
    if [ -f "$SERVICE_FILE" ]; then
        awk -v env_lines="$(profile_env)" -v args="$SERVER_ARGS" -v bin="$BIN_PATH" '
            env_lines && /^(Environment=|export )(GOMEMLIMIT|GOGC|GOMAXPROCS)=/ { next }
            /^ExecStart=|^command_args=/ {
                if (env_lines) print env_lines
                if (/^ExecStart=/) print "ExecStart=" bin " " args
                else print "command_args=\"" args "\""
                next
            }
            { print }
        ' "$SERVICE_FILE"
    elif [ "$INIT_SYSTEM" = systemd ]; then
        printf '[Unit]\n'
        printf 'Description=TokZip WAN Deduplication Relay Server\n'
        printf 'After=network-online.target\n'
        printf 'Wants=network-online.target\n\n'
        printf '[Service]\n'
        printf 'Type=simple\n'
        printf 'WorkingDirectory=%s\n' "$INSTALL_DIR"
        profile_env
        printf 'ExecStart=%s %s\n' "$BIN_PATH" "$SERVER_ARGS"
        printf 'Restart=always\n'
        printf 'RestartSec=3\n'
        printf 'LimitNOFILE=65536\n'
        printf 'NoNewPrivileges=true\n\n'
        printf '[Install]\n'
        printf 'WantedBy=multi-user.target\n'
    else
        printf '#!/sbin/openrc-run\n\n'
        printf 'name="tokzip-server"\n'
        printf 'description="TokZip WAN Deduplication Relay Server"\n'
        profile_env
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
    fi
}

write_service() {
    if [ "$SERVER_ARGS" = "$PREVIOUS_ARGS" ] && [ "$PROFILE" = preserved ]; then return; fi
    render_service > "${SERVICE_FILE}.tmp"
    if [ "$INIT_SYSTEM" = systemd ]; then chmod 644 "${SERVICE_FILE}.tmp"; else chmod 755 "${SERVICE_FILE}.tmp"; fi
    mv -f "${SERVICE_FILE}.tmp" "$SERVICE_FILE"
}

service_ready() {
    service_active || return 1
    sockets="$(cat "$PROC_DIR/net/tcp" "$PROC_DIR/net/tcp6" 2>/dev/null | awk -v port="$LISTEN_PORT" '
        $4 == "0A" && $2 ~ (":" sprintf("%04X", port) "$") { printf "socket:[%s] ", $10 }')"
    [ -n "$sockets" ] || return 1
    for exe in "$PROC_DIR"/[0-9]*/exe; do
        [ "$exe" -ef "$BIN_PATH" ] || continue
        for descriptor in "${exe%/*}"/fd/*; do
            link="$(readlink "$descriptor" 2>/dev/null)" || continue
            case " $sockets" in *" $link "*) return 0 ;; esac
        done
    done
    return 1
}

if [ "$INIT_SYSTEM" != none ]; then
    write_service
    if [ "$INIT_SYSTEM" = systemd ]; then
        systemctl daemon-reload || die "systemd daemon-reload failed."
    fi
    if [ "$PREVIOUS_STATE" = new ]; then
        if [ "$INIT_SYSTEM" = systemd ]; then
            systemctl enable tokzip-server || die "systemd enable failed."
            systemctl restart tokzip-server || die "systemd restart failed."
        else
            rc-update add tokzip-server default || die "OpenRC enable failed."
            rc-service tokzip-server start || die "OpenRC start failed."
        fi
    elif [ "$PREVIOUS_STATE" = running ]; then
        RESTART_ATTEMPTED=1
        restart_service || die "${INIT_SYSTEM} restart failed."
    fi
else
    log "No systemd or OpenRC detected. Start manually with:"
    if [ -n "${MEM_LIMIT:-}" ]; then
        printf '  GOMEMLIMIT=%s GOGC=%s GOMAXPROCS=1 %s %s\n' "$MEM_LIMIT" "$GC_PERCENT" "$BIN_PATH" "$SERVER_ARGS"
    else
        printf '  %s %s\n' "$BIN_PATH" "$SERVER_ARGS"
    fi
fi

if [ "$INIT_SYSTEM" != none ] && [ "$PREVIOUS_STATE" != inactive ]; then
    attempts=0
    until service_ready; do
        attempts=$((attempts + 1))
        if [ "$attempts" -ge 10 ]; then
            die "Could not verify ${INIT_SYSTEM} service status and tokzip-server listener on port ${LISTEN_PORT}. Check service logs and /proc access."
        fi
        sleep 1
    done
    log "${INIT_SYSTEM} service running and listening on port ${LISTEN_PORT}."
fi
COMMITTED=1

printf '\n'
printf '============================================================\n'
if [ "$INIT_SYSTEM" = none ]; then
    printf 'TokZip Server Files Installed (manual start required; readiness not verified)\n'
elif [ "$PREVIOUS_STATE" = inactive ]; then
    printf 'TokZip Server Files Updated (service left inactive; readiness not verified)\n'
else
    printf 'TokZip Server Installation Complete\n'
fi
printf '============================================================\n'
printf 'Version      : %s\n' "$INSTALLED_VER"
printf 'Init System  : %s\n' "$INIT_SYSTEM"
printf 'Listen Addr  : %s\n' "$LISTEN_ADDR"
printf 'Profile      : %s\n' "$PROFILE"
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
