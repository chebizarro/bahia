#!/usr/bin/env python3
"""Turns `go test -json` output into the report a release reads.

Usage: go-test-report.py TESTS_JSON REPORT_DIR

Writes REPORT_DIR/summary with pass=, fail= and skip= counts of tests, and
REPORT_DIR/failures with each failed test's name and the end of its output,
which the release prints so that a failed release says what failed.
"""
import json
import sys

OUTPUT_LINES_KEPT = 60


def main(tests_json, report_dir):
    counts = {"pass": 0, "fail": 0, "skip": 0}
    output, failed = {}, []
    with open(tests_json, encoding="utf-8", errors="replace") as stream:
        for line in stream:
            try:
                event = json.loads(line)
            except ValueError:
                # Build errors are printed as plain lines between the events.
                output.setdefault((None, None), []).append(line)
                continue
            key = (event.get("Package"), event.get("Test"))
            action = event.get("Action")
            if action == "output":
                output.setdefault(key, []).append(event.get("Output", ""))
            elif action == "fail":
                failed.append(key)
            if action in counts and key[1]:
                counts[action] += 1
    with open(report_dir + "/summary", "w", encoding="utf-8") as summary:
        for outcome, count in counts.items():
            summary.write(f"{outcome}={count}\n")
    with open(report_dir + "/failures", "w", encoding="utf-8") as failures:
        for key in [(None, None)] + failed:
            lines = output.get(key, [])
            if key == (None, None):
                if not lines:
                    continue
                failures.write("OUTPUT THAT IS NOT A TEST EVENT\n")
            else:
                failures.write(f"FAILED {key[0]} {key[1] or '(package)'}\n")
            failures.writelines(lines[-OUTPUT_LINES_KEPT:])


if __name__ == "__main__":
    main(sys.argv[1], sys.argv[2])
