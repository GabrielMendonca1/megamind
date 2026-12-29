"""Compare saved GitHub REST workflow runs and jobs, without network access."""

import argparse
import json
from collections import defaultdict
from datetime import datetime
from pathlib import Path
from statistics import median


def load(path):
    return json.loads(Path(path).read_text(encoding="utf-8"))


def timestamp(value):
    return datetime.fromisoformat(value.replace("Z", "+00:00"))


def stats(values):
    ordered = sorted(values)
    p90 = ordered[(9 * len(ordered) - 1) // 10]  # nearest rank
    return "/".join(f"{v:g}" for v in (median(ordered), p90, ordered[-1]))


def report(samples, evidence):
    groups = defaultdict(lambda: defaultdict(list))
    exceptions = []
    seen = set()
    for variant, run, page in samples:
        # created_at predates all attempts; it would inflate wait on reruns.
        if run.get("run_attempt", 1) != 1:
            raise ValueError("use first attempts only")
        jobs = page["jobs"]
        if page.get("total_count", len(jobs)) != len(jobs):
            raise ValueError("incomplete jobs export; combine all pages")
        created = timestamp(run["created_at"])
        repo = run.get("repository", {}).get("full_name", "?")
        workflow = run.get("path") or run["name"]
        if not jobs:
            state = run.get("conclusion") or run.get("status", "unknown")
            exceptions.append(f"{repo} {variant} {run['id']} {workflow}: {state}, no jobs")
        for job in jobs:
            jid = str(job["id"])
            if (job["run_id"] != run["id"] or job.get("run_attempt", 1) != 1
                    or job.get("head_sha", run["head_sha"]) != run["head_sha"]):
                raise ValueError(f"job {jid} does not belong to this run/attempt")
            if jid in seen:
                raise ValueError(f"duplicate job {jid}")
            seen.add(jid)
            meta = evidence.get(jid, {})
            cache = meta.get("cache", "unknown")
            if cache not in ("cold", "warm", "mixed", "none", "unknown"):
                raise ValueError(f"invalid cache evidence for {jid}")
            labels = tuple(sorted(job.get("labels") or []))
            runner = (job.get("runner_group_name") or "", meta.get("runner") or "")
            key = (repo, workflow, run["head_sha"], run["event"], job["name"], labels, runner, cache)
            status = job["status"]
            result = job.get("conclusion") or status
            if result == "cancelled" and job.get("steps") == []:
                result = "cancelled (zero steps)"
            if status != "completed" or result != "success" or not all(
                    job.get(k) for k in ("started_at", "completed_at")):
                if result == "success":
                    result = "missing timestamps"
                exceptions.append(f"{repo} {variant} {run['id']}/{jid} {job['name']} {labels}: {result}")
                continue
            start = timestamp(job["started_at"])
            end = timestamp(job["completed_at"])
            if not created <= start <= end:
                raise ValueError(f"invalid timestamp order for {jid}")
            wait = (start - created).total_seconds()
            execution = (end - start).total_seconds()
            groups[key][variant].append((wait, execution, wait + execution))

    lines = ["Successful jobs, seconds (median/p90/worst)"]
    for key, variants in sorted(groups.items()):
        repo, workflow, sha, event, job, labels, runner, cache = key
        matched = len(variants) > 1 and labels and cache in ("cold", "warm", "none")
        tag = "matched" if matched else "descriptive"
        pool = " ".join(filter(None, (*labels, *runner))) or "unknown"
        lines.append(f"[{tag}] {repo} {workflow} {sha} {event} {job} runner={pool} cache={cache}")
        for variant, rows in sorted(variants.items()):
            wait, execution, elapsed = map(stats, zip(*rows))
            lines.append(f"  {variant} n={len(rows)} wait={wait} execution={execution} elapsed={elapsed}")
    lines.append(f"Excluded jobs or empty runs ({len(exceptions)}):")
    return "\n".join(lines + exceptions)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--sample", nargs=3, action="append", required=True,
                        metavar=("VARIANT", "RUN_JSON", "JOBS_JSON"))
    parser.add_argument("--evidence", help="optional local JSON of cache and runner evidence by job ID")
    args = parser.parse_args()
    samples = ((name, load(run), load(jobs)) for name, run, jobs in args.sample)
    try:
        print(report(samples, load(args.evidence) if args.evidence else {}))
    except (OSError, ValueError, KeyError, TypeError, AttributeError) as error:
        parser.error(str(error))


if __name__ == "__main__":
    main()
