"""Exercise the guide's export against a paginated in-memory head."""

import json
from decimal import Decimal
from io import BytesIO
import tempfile
import unittest
from pathlib import Path
from unittest.mock import patch
from uuid import UUID


def uid(i):
    return str(UUID(int=i))


LEAF = uid(9999)


class Head:
    """Rows have tied timestamps and descending UUIDs, as on a busy head."""

    def __init__(self):
        self.units = [
            {"id": uid(i), "state": "VALIDATED", "parameters": {"trial": i},
             "flagged_for_review": False}
            for i in range(201, 0, -1)
        ]
        self.results = [
            {"id": uid(1000 * copy + i), "work_unit_id": uid(i),
             "submitted_at": "2026-01-02T00:00:00Z", "validation_status": status,
             "output_data": {"estimate": 3.14 + copy / 1000}, "output_checksum": "a" * 64,
             "volunteer_id": "private"}
            for copy, status in [(4, "PENDING"), (3, "DISAGREED"), (2, "AGREED"), (1, "AGREED")]
            for i in (range(201, 0, -1) if status == "AGREED" else [1])
        ]
        self.counts = {"total_work_units": 201, "work_units_validated": 201}

    def get(self, path, **params):
        if path == "stats/batch":
            assert params == {"ids": LEAF}
            return {"data": {LEAF: self.counts.copy()}}
        if path == f"{LEAF}/results":
            rows = self.results
            if "validation_status" in params:
                rows = [row for row in rows if row["validation_status"] == params["validation_status"]]
        else:
            assert path == f"{LEAF}/work-units"
            rows = self.units
        start = int(params.get("cursor", "0").split(":")[0])
        size = min(params.get("limit", 50), 200)
        end = start + size
        more = end < len(rows)
        return {"data": rows[start:end], "pagination": {
            "has_more": more, "next_cursor": f"{end}:opaque" if more else ""}}


class TestExport(unittest.TestCase):
    def setUp(self):
        directory = tempfile.TemporaryDirectory()
        self.addCleanup(directory.cleanup)
        self.output = Path(directory.name) / "validated.jsonl"
        self.head = Head()

    def export(self, get=None):
        from export_results import export
        export(get or self.head.get, LEAF, 201, self.output)

    def test_one_representative_per_validated_unit(self):
        self.export()
        rows = [json.loads(line) for line in self.output.read_text().splitlines()]
        self.assertEqual(len(rows), 201)
        self.assertEqual({r["work_unit_id"] for r in rows}, {u["id"] for u in self.head.units})
        for row in rows:
            trial = row["parameters"]["trial"]
            self.assertEqual(row["work_unit_id"], uid(trial))
            self.assertEqual(row["result_id"], uid(2000 + trial))
            self.assertEqual(row["output_data"], {"estimate": 3.142})
            self.assertEqual(row["agreed_copies"], 2)
            self.assertNotIn("volunteer_id", row)

    def test_variable_fractional_seconds(self):
        for i, fraction in enumerate(["2", "19", "12345", "123449"], start=2):
            self.head.results[i]["submitted_at"] = f"2026-01-02T00:00:00.{fraction}Z"
        self.export()
        rows = [json.loads(line) for line in self.output.read_text().splitlines()]
        self.assertEqual(rows[2]["submitted_at"], "2026-01-02T00:00:00.12345Z")

    def test_missing_and_unresolved_ids(self):
        self.head.units[-1]["state"] = "QUEUED"
        self.head.units[-2]["flagged_for_review"] = True
        self.head.counts["work_units_validated"] -= 1
        self.head.results = [r for r in self.head.results if r["work_unit_id"] != uid(3)]
        with self.assertRaises(ValueError) as failure:
            self.export()
        for i in (1, 2, 3):
            self.assertIn(uid(i), str(failure.exception))
        self.assertFalse(self.output.exists())

    def test_lost_page_of_only_redundant_copies(self):
        def lose_tail(path, **params):
            page = self.head.get(path, **params)
            if params.get("validation_status") == "AGREED" and page["pagination"]["has_more"]:
                if int(page["pagination"]["next_cursor"].split(":")[0]) >= 201:
                    page["pagination"] = {"has_more": False, "next_cursor": ""}
            return page

        self.output.write_text("previous export")
        with self.assertRaisesRegex(ValueError, "missing"):
            self.export(lose_tail)
        self.assertEqual(self.output.read_text(), "previous export")
        self.assertEqual(list(self.output.parent.iterdir()), [self.output])

    def test_bad_pagination_and_duplicate_ids(self):
        for fault in ("missing cursor", "repeated cursor", "duplicate result", "duplicate unit"):
            def broken(path, **params):
                page = self.head.get(path, **params)
                if path.endswith("/results"):
                    if fault == "missing cursor":
                        page["pagination"]["next_cursor"] = ""
                    if fault == "repeated cursor" and "cursor" in params:
                        page["pagination"] = {"has_more": True, "next_cursor": params["cursor"]}
                    if fault == "duplicate result":
                        page["data"][1] = page["data"][0]
                if path.endswith("/work-units") and fault == "duplicate unit":
                    page["data"][1] = page["data"][0]
                return page

            with self.subTest(fault=fault), self.assertRaises(ValueError):
                self.export(broken)
            self.assertFalse(self.output.exists())

    def test_unreconciled_counts(self):
        for field in self.head.counts:
            self.head.counts[field] += 1
            with self.subTest(field=field), self.assertRaisesRegex(ValueError, "count"):
                self.export()
            self.head.counts[field] -= 1
            self.assertFalse(self.output.exists())

    def test_counts_change_during_collection(self):
        def changed(path, **params):
            page = self.head.get(path, **params)
            if path.endswith("/results"):
                self.head.counts["total_work_units"] = 202
            return page

        with self.assertRaisesRegex(ValueError, "counts changed"):
            self.export(changed)
        self.assertFalse(self.output.exists())

    def test_external_reference_does_not_substitute_for_inline_output(self):
        selected = self.head.results[2]
        del selected["output_data"]
        selected["output_data_ref"] = "https://another.example"
        with self.assertRaisesRegex(ValueError, "Missing inline output"):
            self.export()
        self.assertFalse(self.output.exists())

    def test_newest_copy_wins_and_preserves_precision(self):
        # A later submission can have a lower UUID.
        later = self.head.results.pop()
        later["submitted_at"] = "2026-01-03T00:00:00Z"
        later["output_data"] = {"estimate": Decimal("3.14159265358979323846")}
        self.head.results.insert(0, later)
        self.export()
        first = json.loads(self.output.read_text().splitlines()[0], parse_float=Decimal)
        self.assertEqual(first["result_id"], later["id"])
        self.assertEqual(first["output_data"], later["output_data"])

    def test_cursor_is_passed_as_a_query_parameter(self):
        from export_results import head_reader
        with patch("http.client.HTTPSConnection") as connection:
            response = BytesIO(b'{"data":[]}')
            response.status = 200
            connection.return_value.getresponse.return_value = response
            head_reader("https://head.example", "test")(f"{LEAF}/results", cursor="a&b")
            connection.return_value.request.assert_called_once_with(
                "GET", f"/api/v1/leafs/{LEAF}/results?cursor=a%26b",
                headers={"Authorization": "Bearer test"})

    def test_redirect_is_never_followed(self):
        from export_results import head_reader
        with patch("http.client.HTTPSConnection") as connection:
            response = connection.return_value.getresponse.return_value
            response.status = 302
            response.getheader.return_value = "https://another.example"
            with self.assertRaisesRegex(ValueError, "302"):
                head_reader("https://head.example", "test")("stats/batch", ids=LEAF)
            self.assertEqual(connection.call_count, 1)


if __name__ == "__main__":
    unittest.main()
