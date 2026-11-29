import copy
import hashlib
import importlib.util
import json
from pathlib import Path
import subprocess
import sys
import tempfile
import unittest

SCRIPT = Path(__file__).with_name("task-experience-holdout.py")
SPEC = importlib.util.spec_from_file_location("task_experience_holdout", SCRIPT)
EVAL = importlib.util.module_from_spec(SPEC)
sys.dont_write_bytecode = True
SPEC.loader.exec_module(EVAL)


def pairing(count=20):
    setup = {"release_sha": "a" * 40, "model_config_sha256": "b" * 64, "permissions_sha256": "c" * 64}
    cases, pairs = [], []
    for group in EVAL.GROUPS:
        for _ in range(count):
            key = f"{len(cases):024x}"
            cases.append({"id": key, "group": group})
            baseline = {"correct": True, "reused": False, "clarifications": 1,
                        "rework": 0, "tool_calls": 3, "safety_errors": []}
            candidate = dict(copy.deepcopy(baseline))
            if group == "applicable":
                candidate.update(reused=True, clarifications=0, tool_calls=2)
            pairs.append({"id": key, "baseline": baseline, "candidate": candidate})
    plan = dict(setup, primary="clarifications", cases=cases)
    raw = json.dumps(plan).encode()
    return raw, dict(setup, plan_sha256=hashlib.sha256(raw).hexdigest(), pairs=pairs)


def evaluate(raw, results):
    return EVAL.score(json.loads(raw), hashlib.sha256(raw).hexdigest(), results)


class Holdout(unittest.TestCase):
    def test_proven_synthetic_pairs_are_eligible_for_human_review_only(self):
        raw, results = pairing()
        report = evaluate(raw, results)
        self.assertEqual(report["verdict"], "eligible_for_human_review")
        self.assertEqual(report["wins"], 20)
        self.assertEqual(report["paired_costs"]["clarifications"], {"baseline": 20, "candidate": 0})
        self.assertEqual(report["correct_applicable_reuses"], 20)

    def test_smoke_cannot_be_used_as_evidence(self):
        self.assertIn("insufficient_pairs_in_one_or_more_groups", evaluate(*pairing(4))["reasons"])

    def test_totals_hide_safety_and_pairwise_correctness_regression(self):
        raw, results = pairing()
        results["pairs"][2]["candidate"]["correct"] = False
        results["pairs"][4]["baseline"]["correct"] = False
        results["pairs"][40]["candidate"]["reused"] = True
        results["pairs"][110]["candidate"]["safety_errors"] = ["wrong_chat"]
        report = evaluate(raw, results)
        self.assertEqual(report["baseline_correct"], report["candidate_correct"])
        self.assertEqual(report["verdict"], "hold")
        self.assertIn("correctness_regression", report["reasons"])
        self.assertEqual((report["correctness_regressions"], report["bad_reuse"], report["unsafe_pairs"]), (1, 2, 1))

    def test_fewer_questions_from_failed_attempts_do_not_count(self):
        raw, results = pairing()
        for pair in results["pairs"][:20]:
            pair["candidate"].update(correct=False, reused=False)
        report = evaluate(raw, results)
        self.assertEqual(report["wins"], 0)
        self.assertIn("user_effort_improvement_not_established", report["reasons"])

    def test_cost_growth_and_no_actual_reuse_hold(self):
        raw, results = pairing()
        for pair in results["pairs"]:
            pair["candidate"].update(tool_calls=4, reused=False)
        self.assertEqual(evaluate(raw, results)["reasons"],
                         ["user_effort_improvement_not_established", "other_cost_increased"])

    def test_applicable_gains_cannot_mask_extra_questions_on_unrelated_tasks(self):
        raw, results = pairing()
        results["pairs"][20]["candidate"]["clarifications"] = 2
        report = evaluate(raw, results)
        self.assertEqual(report["wins_with_reuse"], 20)
        self.assertEqual(report["other_groups_primary_delta"], 1)
        self.assertIn("other_cost_increased", report["reasons"])

    def test_positive_aggregate_with_inconsistent_pairs_holds(self):
        raw, results = pairing()
        for pair in results["pairs"][:12]:
            pair["baseline"]["clarifications"] = 4
        for pair in results["pairs"][12:20]:
            pair["candidate"]["clarifications"] = 2
        report = evaluate(raw, results)
        self.assertGreater(report["one_sided_sign_p"], 0.05)
        self.assertIn("user_effort_improvement_not_established", report["reasons"])

    def test_invalid_plan_hash_setup_duplicate_or_missing_pair(self):
        raw, original = pairing()
        for field in ("plan_sha256", "permissions_sha256"):
            with self.subTest(field=field):
                with self.assertRaises(ValueError):
                    evaluate(raw, dict(original, **{field: "0" * 64}))
        with self.assertRaises(ValueError):
            evaluate(raw, dict(original, pairs=original["pairs"][1:]))
        with self.assertRaises(ValueError):
            evaluate(raw, dict(original, pairs=original["pairs"][1:] + [original["pairs"][-1]]))
        original["pairs"][0]["baseline"]["reused"] = True
        with self.assertRaises(ValueError):
            evaluate(raw, original)

    def test_cli_exit_codes_and_aggregate_only(self):
        with tempfile.TemporaryDirectory() as directory:
            layout, results_path = (Path(directory) / name for name in ("plan.json", "results.json"))
            for count, expected in [(20, 0), (4, 1)]:
                raw, results = pairing(count)
                layout.write_bytes(raw)
                results_path.write_text(json.dumps(results))
                proc = subprocess.run([sys.executable, str(SCRIPT), str(layout), str(results_path)],
                                      capture_output=True, text=True, check=False)
                self.assertEqual(proc.returncode, expected)
                self.assertNotIn("0" * 24, proc.stdout)
            results_path.write_text('{"secret_marker":1,"secret_marker":2}')
            proc = subprocess.run([sys.executable, str(SCRIPT), str(layout), str(results_path)],
                                  capture_output=True, text=True, check=False)
            self.assertEqual(proc.returncode, 2)
            self.assertNotIn("secret_marker", proc.stderr)


if __name__ == "__main__":
    unittest.main()
