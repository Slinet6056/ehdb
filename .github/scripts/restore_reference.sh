#!/usr/bin/env bash
set -euo pipefail

# Only the reference container sees the release. It has no network or cloud credentials.
docker run -d --name ehdb-reference --network none \
  -e POSTGRES_HOST_AUTH_METHOD=trust \
  -v "$PWD/ehentai_db.dump:/snapshot:ro" postgres:17

for _ in {1..60}; do
  if docker exec ehdb-reference pg_isready -h 127.0.0.1 -U postgres; then
    break
  fi
  sleep 1
done

# Comparison needs the base tables only. Skip indexes and materialized view refreshes.
docker exec -u postgres ehdb-reference bash -euo pipefail -c '
  pg_restore -l /snapshot | grep -v " MATERIALIZED VIEW DATA " > /tmp/reference.list
  pg_restore -e --no-owner --no-privileges --no-comments --section=pre-data --section=data \
    -L /tmp/reference.list -d postgres /snapshot
'
