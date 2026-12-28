import unittest

if __package__:
    from .ci_timings import report
else:
    from ci_timings import report


def sample(i, variant="serial"):
    run = dict(id=i, name="CI", event="pull_request", head_sha="abc",
               created_at="2026-01-01T00:00:00Z")
    job = dict(id=i + 100, run_id=i, name="server", labels=["ubuntu-24.04"],
               status="completed", conclusion="success", started_at="2026-01-01T00:00:05Z",
               completed_at=f"2026-01-01T00:00:{i + 5:02d}Z")
    return variant, run, dict(jobs=[job], total_count=1)


class TimingsTest(unittest.TestCase):
    def test_distribution_and_wait(self):
        samples = [sample(i) for i in range(1, 11)] + [sample(11, "sharded")]
        evidence = {str(i + 100): {"cache": "warm"} for i in range(1, 12)}
        text = report(samples, evidence)
        self.assertIn("[matched]", text)
        self.assertIn("serial n=10 wait=5/5/5 execution=5.5/9/10 elapsed=10.5/14/15", text)
        self.assertIn("sharded n=1 wait=5/5/5 execution=11/11/11 elapsed=16/16/16", text)

    def test_unmatched(self):
        for field, value in [("head_sha", "def"), ("event", "push"), ("labels", ["macos-latest"]),
                             ("cache", "cold"), ("runner", "arm64"), ("cache", "unknown"),
                             ("runner_group_name", "another pool")]:
            with self.subTest(field=field):
                other = sample(2, "sharded")
                evidence = {"101": {"cache": "warm"}, "102": {"cache": "warm"}}
                target = other[1] if field in other[1] else other[2]["jobs"][0]
                if field in ("cache", "runner"):
                    target = evidence["102"]
                target[field] = value
                self.assertEqual(report([sample(1), other], evidence).count("[descriptive]"), 2)
        self.assertNotIn("[matched]", report([sample(1), sample(2, "sharded")], {}))

    def test_non_success_is_not_a_timing(self):
        samples = []
        for i, result in enumerate(["cancelled", "failure", "skipped", None], 1):
            item = sample(i)
            job = item[2]["jobs"][0]
            job.update(conclusion=result, steps=[])
            if not result:
                job.update(status="queued", started_at=None, completed_at=None)
            samples.append(item)
        text = report(samples, {})
        self.assertNotIn("execution=", text)
        self.assertEqual(text.count("failure"), 1)
        for status in ["cancelled (zero steps)", "queued", "skipped"]:
            self.assertIn(status, text)

    def test_export_integrity(self):
        with self.assertRaisesRegex(ValueError, "duplicate"):
            report([sample(1), sample(1)], {})
        for field in ["total_count", "run_attempt", "run_id"]:
            item = sample(1)
            target = {"total_count": item[2], "run_attempt": item[1], "run_id": item[2]["jobs"][0]}
            target[field][field] = 2
            with self.assertRaises(ValueError):
                report([item], {})
