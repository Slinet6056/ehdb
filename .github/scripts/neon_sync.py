"""Run the existing sync CLI against Neon or check it against the live release."""

import json
import os
import subprocess
import sys
from datetime import datetime, timezone
from pathlib import Path
from urllib.parse import unquote, urlsplit
from urllib.request import Request, urlopen


def database(url):
    uri = urlsplit(url)
    if not (uri.scheme in ("postgres", "postgresql") and uri.hostname
            and uri.hostname.endswith(".neon.tech") and "-pooler." not in uri.hostname
            and uri.username and uri.password and uri.path.strip("/")):
        raise SystemExit("NEON_DATABASE_URL must be a direct Neon PostgreSQL URL")
    return dict(host=uri.hostname, port=uri.port or 5432, dbname=unquote(uri.path[1:]),
                user=unquote(uri.username), password=unquote(uri.password), sslmode="verify-full")


def query(sql, *, reference=False, **params):
    # Never put passwords in argv or pass the Neon credentials to the reference database.
    cmd = ["docker", "exec", "-i", "-u", "postgres", "ehdb-reference"] if reference else []
    cmd += ["psql", "-XqAt", "-v", "ON_ERROR_STOP=1"]
    for key, value in params.items():
        cmd += ["-v", f"{key}={value}"]
    return subprocess.check_output(cmd, input=sql, text=True).strip()


def finish_interrupted():
    path = Path(os.environ["EHDB_SYNC_ATTEMPT_FILE"])
    if not path.exists():
        return
    attempt = json.loads(path.read_text())
    updated = query("""
        UPDATE public.sync_state SET status = 'failed', finished_at = clock_timestamp()
        WHERE host = :'host' AND task = :'task' AND started_at = :'started_at'::timestamptz
          AND status = 'running' AND finished_at IS NULL
        RETURNING task;
    """, **attempt)
    if updated:
        print(f"Marked interrupted {updated} attempt as failed.")


def crawl(db, task, part=0, end=0):
    if query("SELECT EXISTS (SELECT FROM gallery) AND EXISTS (SELECT FROM torrent)") != "t":
        raise SystemExit("Seed the Neon database before running the crawler")
    crawler = dict(host="exhentai.org", cookies=os.environ.pop("EHENTAI_COOKIES", ""),
                   retry_times=3, transient_retry_times=6, wait_for_ip_unban=True,
                   page_delay_seconds=5 if task == "backfill" else 1,
                   api_delay_seconds=1 if task == "sync" else 3, flaresolverr_enabled=False)
    with open("config.yaml", "x") as config:
        json.dump(dict(database=db, crawler=crawler), config)

    def run(*args):
        subprocess.run(["./bin/ehdb-sync", *args], check=True)

    if task == "sync":
        run("sync", "-offset", "12")
        run("torrent-sync")
    elif task == "backfill":
        run("backfill", "-offset", "336")
    elif task == "resync":
        # Eighteen disjoint 5-day intervals use the same timestamp across all runners.
        stop = end - part * 5 * 86400
        pairs = query("""
            SELECT gid || '/' || token FROM gallery
            WHERE posted >= to_timestamp(:'start'::bigint)
              AND posted < to_timestamp(:'stop'::bigint) ORDER BY gid
        """, start=stop - 5 * 86400, stop=stop)
        if pairs:
            Path("galleries.txt").write_text(pairs)
            run("fetch", "-file", "galleries.txt")
    elif task == "mark":
        run("mark-replaced")
    else:
        raise SystemExit("Unknown task")


STATS = """
SELECT json_build_object(
    'gallery', count(*), 'active', count(*) FILTER (WHERE NOT expunged),
    'tag', (SELECT count(*) FROM tag), 'torrent', (SELECT count(*) FROM torrent),
    'posted', extract(epoch FROM max(posted))::bigint,
    'torrent_id', (SELECT max(id) FROM torrent)
) FROM gallery;
"""

# Compare identical windows. Don't move the cutoff backwards if Neon is behind.
SAMPLE = """
SELECT 'gallery/' || gid, md5(jsonb_build_array(token, title, title_jpn, category, expunged,
       removed, replaced, filecount, tags)::text)
FROM gallery
WHERE posted >= to_timestamp(:'posted'::bigint) - interval '25 hours'
  AND posted <  to_timestamp(:'posted'::bigint) - interval '1 hour'
UNION ALL
SELECT 'torrent/' || id || '/' || gid, md5(jsonb_build_array(name, hash, expunged)::text)
FROM torrent WHERE id > :'torrent_id'::bigint - 2000 AND id <= :'torrent_id'::bigint;
"""


def sample(stats, reference):
    rows = query(SAMPLE, reference=reference, posted=stats["posted"], torrent_id=stats["torrent_id"])
    return dict(row.split("|", 1) for row in rows.splitlines())


def historical_keys(missing):
    """Only downgrade missing keys with evidence that they are obsolete."""
    if not missing:
        return set()
    rows = query("""
        WITH missing AS (
            SELECT split_part(key, '/', 1) AS kind, split_part(key, '/', 2)::int AS id,
                   NULLIF(split_part(key, '/', 3), '')::int AS gid, key
            FROM json_array_elements_text(:'keys'::json) AS keys(key)
        )
        SELECT CASE WHEN g.replaced THEN m.key
                    ELSE m.key || '|' || COALESCE(g.root_gid, g.gid) END
        FROM missing m JOIN gallery g ON g.gid = m.id
        WHERE m.kind = 'gallery'
        UNION ALL
        SELECT m.key || '|' || g.token || '|' || t.hash
        FROM missing m JOIN torrent t ON t.id = m.id AND t.gid = m.gid
        JOIN gallery g ON g.gid = t.gid
        WHERE m.kind = 'torrent' AND t.hash IS NOT NULL;
    """, reference=True, keys=json.dumps(missing))
    history = set()
    galleries = {}
    tokens = {}
    torrents = {}
    for row in rows.splitlines():
        if row.startswith("gallery/"):
            key, _, root = row.partition("|")
            if root:
                galleries[int(key.split("/")[1])] = int(root)
            else:
                history.add(key)
        else:
            key, token, digest = row.split("|")
            gid = int(key.split("/")[2])
            tokens[gid] = token
            torrents[key] = (gid, digest)

    # A newer version may have appeared after the live snapshot. Look outside
    # the sample window, but only verify successors already present on Neon.
    successors = {}
    if galleries and len(galleries) <= 25:
        rows = query("""
            SELECT DISTINCT ON (m.key) m.key, g.gid, g.token
            FROM json_each_text(:'roots'::json) AS m
            JOIN gallery g ON g.root_gid = m.value::int AND g.gid > m.key::int
            WHERE NOT g.replaced
            ORDER BY m.key, g.gid DESC;
        """, roots=json.dumps(galleries))
        for row in rows.splitlines():
            old, gid, token = row.split("|")
            successors.setdefault(int(gid), set()).add(int(old))
            tokens[int(gid)] = token

    # One bounded request per comparison. Large gaps need investigation.
    if not tokens:
        return history
    if len(tokens) > 25:
        print("::warning::More than 25 galleries to verify. Skipping upstream verification.")
        return history
    payload = dict(method="gdata", gidlist=list(tokens.items()), namespace=1)
    request = Request("https://api.e-hentai.org/api.php", data=json.dumps(payload).encode(),
                      headers={"Content-Type": "application/json"})
    try:
        with urlopen(request, timeout=20) as response:
            metadata = json.load(response)["gmetadata"]
        current = {}
        replaced = set()
        torrent_gids = {gid for gid, _ in torrents.values()}
        for item in metadata:
            if item.get("error"):
                continue
            gid = int(item["gid"])
            # Apply the same predecessor rule as the gallery importer.
            for old in successors.get(gid, ()):
                if (int(item.get("parent_gid") or 0) == old
                        or int(item.get("first_gid") or 0) == galleries[old]):
                    replaced.add(f"gallery/{old}")
            if gid not in torrent_gids:
                continue
            hashes = {t["hash"].lower() for t in item["torrents"]}
            if len(hashes) == int(item["torrentcount"]) and all(hashes):
                current[gid] = hashes
    except (OSError, ValueError, KeyError, TypeError, AttributeError):
        print("::warning::Could not verify upstream metadata. Missing keys remain failures.")
        return history
    history.update(replaced)
    for key, (gid, digest) in torrents.items():
        if gid in current and digest.lower() not in current[gid]:
            history.add(key)
    return history


def compare():
    live = json.loads(query(STATS, reference=True))
    neon = json.loads(query(STATS))
    if not live["posted"] or not live["torrent_id"]:
        raise SystemExit("Empty live reference")
    expected = sample(live, True)
    actual = sample(live, False)
    missing = expected.keys() - actual.keys()
    history = historical_keys(sorted(missing))
    missing = sorted(missing - history)
    extra = sorted(actual.keys() - expected.keys())
    changed = sorted(k for k in expected.keys() & actual.keys() if expected[k] != actual[k])
    issues = []
    report = ["## Neon vs live", "", "| Metric | Live | Neon | Delta |", "|---|---:|---:|---:|"]
    for key in ("gallery", "active", "tag", "torrent"):
        report.append(f"| {key} | {live[key]} | {neon[key]} | {neon[key]-live[key]:+} |")
    for label, stats in (("Live", live), ("Neon", neon)):
        latest = datetime.fromtimestamp(stats["posted"], timezone.utc) if stats["posted"] else "empty"
        report.append(f"\n{label} latest gallery {latest}, max torrent ID {stats['torrent_id']}")
    report.append("\nGallery 24h ending 1h before live latest, last 2000 live torrent ID values.")
    if history:
        report.append(f"\nHistorical keys absent from Neon ({len(history)}) " + ", ".join(sorted(history)[:10]))
    for name, keys in (("Missing", missing), ("Extra", extra), ("Changed", changed)):
        report.append(f"\n{name} on Neon ({len(keys)}) " + ", ".join(keys[:10]))
    for table in ("gallery", "torrent"):
        count = sum(k.startswith(table + "/") for k in expected)
        report.append(f"\nSampled {table} keys in live ({count})")
        if not count:
            issues.append(f"empty {table} reference sample")
    if any(neon[key] < live[key] for key in ("gallery", "tag", "torrent")):
        print("::warning::Some Neon table counts are lower than live.")
    if history:
        print("::warning::Neon lacks replaced galleries or retired torrents. See the summary for IDs.")
    if missing:
        issues.append("missing reference keys")
    for key in ("posted", "torrent_id"):
        if not neon[key] or neon[key] < live[key]:
            issues.append(f"Neon behind live on {key}")
    if changed:
        print("::warning::Sampled metadata differs. Check the summary for IDs.")
    summary = "\n".join(report)
    print(summary)
    if "GITHUB_STEP_SUMMARY" in os.environ:
        with open(os.environ["GITHUB_STEP_SUMMARY"], "a") as output:
            print(summary, file=output)
    if issues:
        raise SystemExit(", ".join(issues))


if __name__ == "__main__":
    os.umask(0o077)
    db = database(os.environ.pop("NEON_DATABASE_URL", ""))
    os.environ.update(PGHOST=db["host"], PGPORT=str(db["port"]), PGUSER=db["user"],
                      PGDATABASE=db["dbname"], PGPASSWORD=db["password"],
                      PGSSLMODE=db["sslmode"], PGSSLROOTCERT="/etc/ssl/certs/ca-certificates.crt",
                      PGCONNECT_TIMEOUT="20")
    if sys.argv[1] == "compare":
        os.environ["PGOPTIONS"] = "-c default_transaction_read_only=on"
        compare()
    else:
        if os.environ.get("GITHUB_ACTIONS") != "true":
            raise SystemExit("Neon writes are restricted to GitHub Actions")
        if sys.argv[1] == "finish-interrupted":
            finish_interrupted()
        else:
            crawl(db, sys.argv[1], *map(int, sys.argv[2:]))
