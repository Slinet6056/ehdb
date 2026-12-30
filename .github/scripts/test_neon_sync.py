import io
import json
import unittest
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

    @patch("neon_sync.query", side_effect=["t", ""] * 6)
    @patch("builtins.open", new_callable=mock_open)
    def test_monthly_ranges(self, config, query):
        for part in range(6):
            neon_sync.crawl({}, "resync", part, 90 * 86400)
        ranges = [q.kwargs for q in query.call_args_list if q.kwargs]
        self.assertEqual(ranges, [
            dict(start=(day - 15) * 86400, stop=day * 86400) for day in range(90, 0, -15)
        ])

    @patch("neon_sync.os.environ", {})
    @patch("sys.stdout", new_callable=io.StringIO)
    def test_compare(self, output):
        stats = dict(gallery=3, active=2, tag=4, torrent=5, posted=10, torrent_id=20)
        live = {"gallery/1": "a", "torrent/20/1": "b"}
        with patch("neon_sync.query", return_value=json.dumps(stats)):
            with patch("neon_sync.sample", side_effect=[live, {"gallery/1": "a"}]):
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
