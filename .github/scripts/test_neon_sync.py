import io
import json
import unittest
from pathlib import Path
from tempfile import TemporaryDirectory
from unittest.mock import call, mock_open, patch

import neon_sync


class NeonSyncTest(unittest.TestCase):
    def test_direct_connection(self):
        db = neon_sync.database("postgresql://owner:a%40b@ep-test.us.neon.tech/ehdb")
        self.assertEqual(db["sslmode"], "verify-full")
        self.assertEqual(db["password"], "a@b")
        for host in ("localhost", "ep-test-pooler.us.neon.tech", "us.neon.tech.example.org"):
            with self.subTest(host=host), self.assertRaises(SystemExit):
                neon_sync.database(f"postgresql://owner:test@{host}/ehdb")

    @patch("neon_sync.subprocess.run")
    @patch("neon_sync.query", return_value="t")
    @patch("builtins.open", new_callable=mock_open)
    def test_incremental_commands(self, config, query, run):
        neon_sync.crawl({}, "sync")
        self.assertEqual(run.call_args_list, [
            call(["./bin/ehdb-sync", "sync", "-offset", "12"], check=True),
            call(["./bin/ehdb-sync", "torrent-sync"], check=True),
        ])

    @patch("neon_sync.query", side_effect=["t", ""] * 18)
    @patch("builtins.open", new_callable=mock_open)
    def test_monthly_ranges(self, config, query):
        for part in range(18):
            neon_sync.crawl({}, "resync", part, 90 * 86400)
        ranges = [q.kwargs for q in query.call_args_list if q.kwargs]
        self.assertEqual(ranges, [
            dict(start=(day - 5) * 86400, stop=day * 86400) for day in range(90, 0, -5)
        ])

    @patch("neon_sync.os.environ", {})
    @patch("sys.stdout", new_callable=io.StringIO)
    def test_compare(self, output):
        stats = dict(gallery=3, active=2, tag=4, torrent=5, posted=10, torrent_id=20)
        live = {"gallery/1": "a", "torrent/20/1": "b"}
        with patch("neon_sync.query", return_value=json.dumps(stats)):
            for historical in (set(), {"torrent/20/1"}):
                with patch("neon_sync.sample", side_effect=[live, {"gallery/1": "a"}]), \
                        patch("neon_sync.historical_keys", return_value=historical):
                    if historical:
                        neon_sync.compare()
                        self.assertIn("Historical keys absent from Neon (1) torrent/20/1", output.getvalue())
                    else:
                        with self.assertRaisesRegex(SystemExit, "missing reference keys"):
                            neon_sync.compare()
            with patch("neon_sync.sample", side_effect=[live, {**live, "gallery/1": "c", "gallery/2": "d"}]):
                neon_sync.compare()
                self.assertIn("Changed on Neon (1) gallery/1", output.getvalue())
                self.assertIn("Extra on Neon (1) gallery/2", output.getvalue())
        for field in ("posted", "torrent_id"):
            older = dict(stats, **{field: stats[field] - 1})
            with patch("neon_sync.query", side_effect=[json.dumps(stats), json.dumps(older)]), \
                    patch("neon_sync.sample", return_value=live), self.assertRaisesRegex(SystemExit, field):
                neon_sync.compare()

    @patch("neon_sync.urlopen")
    @patch("neon_sync.query", return_value="gallery/1\ntorrent/10/2|token|old\ntorrent/11/2|token|active")
    def test_only_confirmed_history_is_ignored(self, query, urlopen):
        keys = ["gallery/1", "gallery/3", "torrent/10/2", "torrent/11/2"]
        response = urlopen.return_value.__enter__.return_value
        item = dict(gid=2, torrentcount="1", torrents=[dict(hash="active")])
        response.read.return_value = json.dumps(dict(gmetadata=[item]))
        self.assertEqual(neon_sync.historical_keys(keys), {"gallery/1", "torrent/10/2"})
        self.assertEqual(json.loads(urlopen.call_args.args[0].data)["gidlist"], [[2, "token"]])
        item["torrentcount"] = "2"
        response.read.return_value = json.dumps(dict(gmetadata=[item]))
        self.assertEqual(neon_sync.historical_keys(keys), {"gallery/1"})
        urlopen.side_effect = TimeoutError()
        self.assertEqual(neon_sync.historical_keys(keys), {"gallery/1"})

    @patch("neon_sync.urlopen")
    @patch("neon_sync.query")
    def test_gallery_replaced_after_snapshot(self, query, urlopen):
        key = "gallery/4450270"
        live = key + "|4412898"
        neon = "4450270|4450652|token"
        for item, confirmed in [
            (dict(gid=4450652, parent_gid="4450270"), True),
            (dict(gid=4450652, first_gid="4412898"), True),
            (dict(gid=4450652, first_gid="123"), False),
            (dict(gid=4450653, parent_gid="4450270"), False),
            (dict(gid=4450652, error="unavailable"), False),
        ]:
            with self.subTest(item=item):
                query.side_effect = [live, neon]
                urlopen.return_value.__enter__.return_value.read.return_value = json.dumps(dict(gmetadata=[item]))
                self.assertEqual(neon_sync.historical_keys([key]), {key} if confirmed else set())
                self.assertEqual(json.loads(urlopen.call_args.args[0].data)["gidlist"], [[4450652, "token"]])
        query.side_effect = [live, neon]
        urlopen.side_effect = TimeoutError()
        self.assertFalse(neon_sync.historical_keys([key]))
        urlopen.reset_mock()
        query.side_effect = [live, ""]
        self.assertFalse(neon_sync.historical_keys([key]))
        urlopen.assert_not_called()

    @patch("neon_sync.urlopen")
    @patch("neon_sync.query", side_effect=["gallery/1|1\ntorrent/10/2|token|active", "1|2|token"])
    def test_successor_and_torrent_share_request(self, query, urlopen):
        item = dict(gid=2, parent_gid="1", torrentcount="1", torrents=[dict(hash="active")])
        urlopen.return_value.__enter__.return_value.read.return_value = json.dumps(dict(gmetadata=[item]))
        self.assertEqual(neon_sync.historical_keys(["gallery/1", "torrent/10/2"]), {"gallery/1"})
        urlopen.assert_called_once()
        self.assertEqual(json.loads(urlopen.call_args.args[0].data)["gidlist"], [[2, "token"]])

    @patch("neon_sync.urlopen")
    @patch("neon_sync.query")
    def test_large_gaps_do_not_trigger_bulk_requests(self, query, urlopen):
        query.return_value = "\n".join(f"torrent/{i}/{i}|token|hash" for i in range(1, 27))
        self.assertFalse(neon_sync.historical_keys([f"torrent/{i}/{i}" for i in range(1, 27)]))
        urlopen.assert_not_called()

    @patch("neon_sync.query", return_value="")
    def test_interrupted_attempt(self, query):
        with TemporaryDirectory() as directory:
            path = Path(directory) / "attempt.json"
            with patch.dict(neon_sync.os.environ, EHDB_SYNC_ATTEMPT_FILE=str(path)):
                neon_sync.finish_interrupted()
                query.assert_not_called()
                attempt = dict(host="exhentai.org", task="backfill", started_at="2026-12-31T13:04:15.271883Z")
                path.write_text(json.dumps(attempt))
                neon_sync.finish_interrupted()
                self.assertEqual(query.call_args.kwargs, attempt)
                self.assertIn("started_at = :'started_at'::timestamptz", query.call_args.args[0])
                self.assertIn("status = 'running'", query.call_args.args[0])
