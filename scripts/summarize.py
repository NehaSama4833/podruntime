#!/usr/bin/env python3
"""Print the README tables from the raw files in results/vm."""
import csv
import json
import pathlib
import re
import statistics

results = pathlib.Path(__file__).resolve().parent.parent / "results" / "vm"

groups = {}
for line in (results / "cpu.jsonl").read_text().splitlines():
    run = json.loads(line)
    groups.setdefault(re.sub(r" rep=\d+", "", run["load"]["label"]), []).append(run)

print("| run | server threads | req/s (min-max) | p50 ms | p99 ms | periods throttled | errors |")
print("|---|---|---|---|---|---|---|")
for label, runs in groups.items():
    loads = [r["load"] for r in runs]
    usage = [r["pod"]["usage"] for r in runs]
    median = lambda key: statistics.median(x[key] for x in loads)
    rps = [x["rps"] for x in loads]
    throttled = statistics.median(u["cpu_nr_throttled"] / u["cpu_nr_periods"] if u.get("cpu_nr_periods") else 0 for u in usage)
    print(f"| {label} | {loads[0]['server']['threads']} | {median('rps'):.1f} ({min(rps):.1f}-{max(rps):.1f}) "
          f"| {median('p50_ms'):.0f} | {median('p99_ms'):.0f} | {throttled:.0%} | {sum(x['errors'] for x in loads)} |")

print()
print("| load | page cache | limit MiB | answered | exit | peak MiB | anon MiB | file MiB |")
print("|---|---|---|---|---|---|---|---|")
rows = {}
for row in csv.DictReader((results / "memory.csv").open()):
    rows.setdefault((row["mode"], row["cache"], row["limit_mb"]), []).append(row)
for (mode, cache, limit), reps in rows.items():
    def mb(key):
        values = [int(r[key]) for r in reps if r[key]]
        return f"{statistics.median(values) / 2**20:.0f}" if values else "-"
    answered = "/".join(sorted({r["answered"] for r in reps}))
    exits = "/".join(sorted({r["exit"] for r in reps}))
    print(f"| {mode} | {cache} | {limit} | {answered} | {exits} | {mb('peak_bytes')} | {mb('anon_bytes')} | {mb('file_bytes')} |")
