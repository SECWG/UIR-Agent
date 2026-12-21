#!/bin/sh
set -eu
server='' token='' proxy='' data='' checksums='' download_dir=./uir-agent foreground=false
if [ "$#" -eq 2 ]; then
  case "$1" in http://*|https://*) server=$1; token=$2; shift 2;; esac
fi
while [ "$#" -gt 0 ]; do
  if [ "$1" = --foreground ]; then foreground=true; shift; continue; fi
  [ "$#" -ge 2 ] || { echo 'An option value is missing' >&2; exit 2; }
  case "$1" in
    -s|--server) server=$2;;
    -t|--join-token|--token) token=$2;;
    --proxy) proxy=$2;;
    --data-dir) data=$2;;
    --checksums) checksums=$2;;
    --download-dir) download_dir=$2;;
    *) echo 'Unknown option' >&2; exit 2;;
  esac
  shift 2
done
server=${server%/}
case "$server" in http://*|https://*) ;; *) echo 'Provide --server with an HTTP or HTTPS origin' >&2; exit 2;; esac
case "${server#*://}" in ''|*/*|*@*|*\?*|*\#*) echo 'Use a server origin without a path or credentials' >&2; exit 2;; esac
case "$token" in ''|*[!a-zA-Z0-9_-]*) echo 'Invalid join code' >&2; exit 2;; esac
case "${#token}" in 16|43) ;; *) echo 'Invalid join code' >&2; exit 2;; esac
case "$(uname -s)" in Linux) platform=linux;; Darwin) platform=darwin;; *) echo 'Unsupported system' >&2; exit 2;; esac
case "$(uname -m)" in x86_64|amd64) arch=amd64;; aarch64|arm64) arch=arm64;; i386|i486|i586|i686|x86) arch=386;; *) echo 'Unsupported architecture' >&2; exit 2;; esac
[ "$platform/$arch" != darwin/386 ] || { echo 'Unsupported architecture on macOS' >&2; exit 2; }
expected=''
if [ -n "$checksums" ]; then
  entries=,$checksums,
  key=,$platform-$arch=
  expected=${entries#*"$key"}
  expected=${expected%%,*}
  case "$expected" in ''|*[!0-9a-f]*) echo 'No verified Agent program matches this host. Generate a new connection command.' >&2; exit 2;; esac
  [ "${#expected}" -eq 64 ] || { echo 'Invalid Agent checksum' >&2; exit 2; }
fi
command -v curl >/dev/null 2>&1 || { echo 'curl is required. Use Download enrollment in the platform.' >&2; exit 1; }
umask 077
mkdir -p "$download_dir"
temp=$(mktemp -d "$download_dir/.download.XXXXXX")
trap 'rm -f "$temp/uir-agent" "$temp/headers"; rmdir "$temp" 2>/dev/null || true' EXIT
binary=$temp/uir-agent
download_failed() {
  code='' cr=$(printf '\r')
  if [ -f "$temp/headers" ]; then
    while IFS= read -r line; do
      case "$line" in
        [Xx]-[Uu][Ii][Rr]-[Ee][Rr][Rr][Oo][Rr]-[Cc][Oo][Dd][Ee]:*)
          code=${line#*:}; code=${code# }; code=${code%"$cr"};;
      esac
    done < "$temp/headers"
  fi
  case "$code" in
    JOIN_AUTH_FAILED) reason='Connection code is invalid or belongs to another platform.';;
    JOIN_CODE_EXPIRED) reason='Connection code expired.';;
    JOIN_CODE_REVOKED) reason='Connection code was disabled.';;
    JOIN_CODE_DELETED) reason='Connection code was deleted or cleared.';;
    JOIN_CODE_EXHAUSTED) reason='Connection code has reached its device limit.';;
    *) reason='';;
  esac
  if [ -n "$reason" ]; then
    echo "Download failed (HTTP $status, $code): $reason Agent was not started. Generate a new connection command." >&2
  elif [ "$status" = 404 ]; then
    echo "No Agent program published for $platform/$arch. Upload it in Agent management, then retry. Agent was not started." >&2
  else
    echo "Download failed: HTTP $status. Agent was not started. Check the platform address and connection code, then retry." >&2
  fi
}
set -- -q -kfsS --config - --connect-timeout 20 --max-time 300 -D "$temp/headers" -o "$binary" -w '%{http_code}' "$server/agent/releases/uir-agent-$platform-$arch"
[ -z "$proxy" ] || set -- "$@" --proxy "$proxy"
status=$(printf 'header = "Authorization: Bearer %s"\n' "$token" | curl "$@") || {
  download_failed
  exit 1
}
[ "$status" = 200 ] && [ -s "$binary" ] || { echo "Download failed: HTTP $status" >&2; exit 1; }
if [ -n "$expected" ]; then
  actual=$(sha256sum < "$binary" 2>/dev/null || shasum -a 256 < "$binary") ||
    { echo 'Unable to verify the Agent program' >&2; exit 1; }
  [ "${actual%% *}" = "$expected" ] || { echo 'Agent checksum mismatch. Generate a new connection command.' >&2; exit 1; }
fi
chmod 700 "$binary"
[ ! -d "$download_dir/uir-agent" ] || { echo 'Agent destination is a directory' >&2; exit 1; }
mv -f "$binary" "$download_dir/uir-agent"
set -- --server "$server" --join-token -
[ "$foreground" = false ] || set -- "$@" --foreground
[ -z "$proxy" ] || set -- "$@" --proxy "$proxy"
[ -z "$data" ] || set -- "$@" --data-dir "$data"
printf '%s\n' "$token" | "$download_dir/uir-agent" "$@"
