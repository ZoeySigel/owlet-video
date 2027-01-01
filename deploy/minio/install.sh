#!/usr/bin/env bash
set -euo pipefail
umask 077

if [[ $EUID != 0 || $# != 3 || $3 != https://* ]]; then
  echo "Usage as root: $0 MINIO_BINARY MC_BINARY HTTPS_SITE_ORIGIN" >&2
  exit 2
fi
assets=$(cd -- "$(dirname -- "$0")" && pwd)
config=/etc/owlet-video
if ! id -u owlet-minio >/dev/null 2>&1; then
  useradd --system --user-group --no-create-home --shell /usr/sbin/nologin owlet-minio
fi
install -d -m 0755 /usr/local/libexec
install -m 0755 "$1" /usr/local/libexec/owlet-minio
install -m 0755 "$2" /usr/local/libexec/owlet-minio-client
install -m 0644 "$assets/owlet-minio.service" /etc/systemd/system/owlet-minio.service

if [[ ! -e "$config/minio.env" ]]; then
  {
    printf 'MINIO_ROOT_USER=%s\n' "owlet$(openssl rand -hex 8)"
    printf 'MINIO_ROOT_PASSWORD=%s\n' "$(openssl rand -hex 32)"
    printf 'MINIO_API_CORS_ALLOW_ORIGIN=%s\n' "$3"
    printf 'MINIO_API_STALE_UPLOADS_EXPIRY=48h\nMINIO_API_STALE_UPLOADS_CLEANUP_INTERVAL=6h\n'
  } > "$config/minio.env"
fi
systemctl daemon-reload
systemctl enable --now owlet-minio.service
for attempt in {1..30}; do
  if curl --silent --fail --max-time 2 http://127.0.0.1:9000/minio/health/ready >/dev/null; then
    break
  fi
  sleep 1
done
curl --silent --fail --max-time 2 http://127.0.0.1:9000/minio/health/ready >/dev/null

source "$config/minio.env"
export MC_HOST_owlet="http://${MINIO_ROOT_USER}:${MINIO_ROOT_PASSWORD}@127.0.0.1:9000"
export MC_CONFIG_DIR
MC_CONFIG_DIR=$(mktemp -d)
trap 'rm -rf -- "$MC_CONFIG_DIR"' EXIT
mc=/usr/local/libexec/owlet-minio-client
"$mc" mb --ignore-existing owlet/owlet-staging owlet/owlet-media
"$mc" anonymous set none owlet/owlet-staging
"$mc" anonymous set none owlet/owlet-media
"$mc" admin policy create owlet owlet-video "$assets/app-policy.json"
cat <<'EOF' | "$mc" ilm import owlet/owlet-staging
{"Rules":[{"ID":"expire-staging","Status":"Enabled","Filter":{"Prefix":"pending/"},"Expiration":{"Days":3}}]}
EOF

if [[ ! -e "$config/object-storage.env" ]]; then
  app_key="owletapp$(openssl rand -hex 8)"
  app_secret=$(openssl rand -hex 32)
  "$mc" admin user add owlet "$app_key" "$app_secret" >/dev/null
  "$mc" admin policy attach owlet owlet-video --user "$app_key" >/dev/null
  {
    printf 'OBJECT_STORAGE_ENDPOINT=http://127.0.0.1:9000\n'
    printf 'OBJECT_STORAGE_PUBLIC_ENDPOINT=%s\n' "$3"
    printf 'OBJECT_STORAGE_ACCESS_KEY=%s\nOBJECT_STORAGE_SECRET_KEY=%s\n' "$app_key" "$app_secret"
    printf 'OBJECT_STORAGE_DIRECT_UPLOAD=false\nOBJECT_STORAGE_READ_FIRST=false\n'
  } > "$config/object-storage.env"
fi

for service in owlet-video-api owlet-video-worker; do
  dropin="/etc/systemd/system/${service}.service.d"
  install -d -m 0755 "$dropin"
  printf '[Service]\nEnvironmentFile=-%s/object-storage.env\n' "$config" > "$dropin/object-storage.conf"
  chmod 0644 "$dropin/object-storage.conf"
done
systemctl daemon-reload
