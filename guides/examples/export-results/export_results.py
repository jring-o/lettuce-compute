"""Export one representative inline result per validated work unit."""

import argparse
import http.client
import json
import os
import sys
import tempfile
import time
from collections import Counter
from datetime import datetime
from decimal import Decimal
from pathlib import Path
from urllib.parse import urlencode, urlsplit
from uuid import UUID


def head_reader(origin, token):
    """Send the token only to the configured HTTPS origin. Never follow a URL in a response."""
    url = urlsplit(origin)
    if (url.scheme != "https" or not url.hostname or url.username is not None
            or url.path not in ("", "/") or url.query or url.fragment or "\\" in origin):
        raise ValueError("Use the head's HTTPS origin, e.g. https://head.example")
    if not token or not token.isascii() or not token.isprintable():
        raise ValueError("Set ADMIN_KEY to the API key for this head")

    def get(path, **params):
        target = "/api/v1/leafs/" + path + "?" + urlencode(params)
        for attempt in range(4):
            connection = http.client.HTTPSConnection(url.hostname, url.port, timeout=60)
            try:
                connection.request("GET", target, headers={"Authorization": "Bearer " + token})
                response = connection.getresponse()
                if response.status == 200:
                    return json.load(response, parse_float=Decimal)
                if response.status != 429 or attempt == 3:
                    raise ValueError(f"GET {path} returned HTTP {response.status}")
                pause = max(1, min(60, int(response.getheader("Retry-After", "5"))))
            finally:
                connection.close()
            time.sleep(pause)

    return get


def rows(get, path, limit, **filters):
    """Pass each opaque cursor back to the same list with the same filters."""
    cursors, ids = set(), set()
    while True:
        page = get(path, limit=limit, **filters)
        data, meta = page["data"], page["pagination"]
        more, cursor = meta["has_more"], meta["next_cursor"]
        if (not isinstance(data, list) or len(data) > limit or (cursors and not data)
                or not isinstance(more, bool) or not isinstance(cursor, str)
                or more != bool(cursor) or cursor in cursors or (more and len(data) != limit)):
            raise ValueError(f"Invalid or repeated page for {path}")
        for row in data:
            if row["id"] in ids:
                raise ValueError(f"Duplicate row in {path}: {row['id']}")
            ids.add(row["id"])
            yield row
        if not more:
            break
        cursors.add(cursor)
        filters["cursor"] = cursor


def counts(get, leaf):
    stats = get("stats/batch", ids=leaf)["data"][leaf]
    return stats["total_work_units"], stats["work_units_validated"]


def encode(value):
    """Keep decimal measurements at the precision returned by the head."""
    if isinstance(value, Decimal):
        return str(value)
    if isinstance(value, dict):
        return "{" + ",".join(json.dumps(k) + ":" + encode(v) for k, v in sorted(value.items())) + "}"
    if isinstance(value, list):
        return "[" + ",".join(map(encode, value)) + "]"
    return json.dumps(value, allow_nan=False)


def export(get, leaf, expected, output):
    if expected < 1:
        raise ValueError("Expected unit count must be positive")
    before = counts(get, leaf)
    units = {}
    problems = []
    for unit in rows(get, f"{leaf}/work-units", 200):
        uid = unit["id"]
        units[uid] = unit
        if unit["state"] != "VALIDATED" or unit["flagged_for_review"]:
            flag = " flagged for review" if unit["flagged_for_review"] else ""
            problems.append(f"Unresolved unit {uid}: {unit['state']}{flag}")

    validated = {uid for uid, unit in units.items() if unit["state"] == "VALIDATED"}
    observed = (len(units), len(validated))
    if observed != before or len(units) != expected:
        problems.append(f"Unit counts (total, validated): head {before}, listed {observed}, planned {expected}")

    # No result count is exposed. Cross-check the filtered scan against an
    # independent inventory with different page boundaries, so losing even
    # a page consisting entirely of extra copies is detectable.
    path = f"{leaf}/results"
    agreed = {r["id"]: r["work_unit_id"] for r in rows(get, path, 50)
              if r["validation_status"] == "AGREED"}
    copies = Counter(agreed.values())
    chosen = set()
    with tempfile.TemporaryDirectory(dir=output.parent) as tmp:
        partial = Path(tmp) / "results.jsonl"
        with partial.open("w", encoding="utf-8", newline="\n") as out:
            previous = None
            for result in rows(get, path, 40, validation_status="AGREED"):
                rid, uid = result["id"], result["work_unit_id"]
                if result["validation_status"] != "AGREED" or agreed.pop(rid, None) != uid:
                    raise ValueError(f"Agreed submission inventory changed at {rid} for unit {uid}")
                # Match the head's aggregator: newest submission, then highest UUID.
                # Go omits trailing zeros. %f accepts 1–6 digits even on Python 3.9.
                stamp = result["submitted_at"]
                fmt = "%Y-%m-%dT%H:%M:%S.%f%z" if "." in stamp else "%Y-%m-%dT%H:%M:%S%z"
                key = (datetime.strptime(stamp, fmt), UUID(rid))
                if previous is not None and key >= previous:
                    raise ValueError(f"Unexpected submission order at {rid}")
                previous = key
                if uid in chosen:
                    continue
                chosen.add(uid)
                if uid not in validated:
                    problems.append(f"Agreed submission for an unvalidated or unknown unit: {uid}")
                    continue
                if "output_data" not in result:
                    problems.append(f"Missing inline output for unit {uid}, submission {rid}")
                    continue
                record = {
                    "leaf_id": leaf, "work_unit_id": uid, "parameters": units[uid].get("parameters"),
                    "agreed_copies": copies[uid], "result_id": rid,
                    "submitted_at": result["submitted_at"],
                    "artifact_version_id": result.get("artifact_version_id"),
                    "output_checksum": result["output_checksum"], "output_data": result["output_data"],
                }
                out.write(encode(record) + "\n")

        for rid, uid in sorted(agreed.items()):
            problems.append(f"Filtered scan missing submission {rid} for unit {uid}")
        for uid in sorted(validated - chosen):
            problems.append(f"Missing agreed submission for validated unit {uid}")
        if counts(get, leaf) != before:
            problems.append("Head counts changed during export")
        if problems:
            raise ValueError("\n".join(problems))
        partial.chmod(0o600)
        os.replace(partial, output)
    print(f"Exported {len(chosen)} validated units from {sum(copies.values())} agreed submissions to {output}")


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("head", help="HTTPS origin of the head")
    parser.add_argument("leaf", type=UUID)
    parser.add_argument("output", type=Path)
    parser.add_argument("--expected-units", required=True, type=int, help="Planned work units across all batches")
    args = parser.parse_args()
    try:
        get = head_reader(args.head, os.environ.get("ADMIN_KEY"))
        export(get, str(args.leaf), args.expected_units, args.output)
    except (ValueError, KeyError, TypeError, OSError, http.client.HTTPException) as error:
        sys.exit(f"Export failed. Do not archive.\n{error}")


if __name__ == "__main__":
    main()
