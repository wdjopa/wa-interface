#!/bin/sh
# Daily Postgres backup. The whatsmeow_* tables hold the WhatsApp sessions:
# losing them means every number must be paired again.
# Cron example (as root):  0 3 * * * /opt/wa-interface/deploy/backup.sh >> /var/log/wai-backup.log 2>&1
set -eu
cd "$(dirname "$0")/.."
mkdir -p deploy/backups
f="deploy/backups/wai-$(date +%Y%m%d-%H%M).sql.gz"
docker compose exec -T postgres pg_dump -U wai -d wai | gzip > "$f"
chmod 600 "$f"
find deploy/backups -name 'wai-*.sql.gz' -mtime +14 -delete
echo "backup written: $f"
