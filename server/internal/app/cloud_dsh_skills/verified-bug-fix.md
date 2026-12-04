---
author: Morde
name: verified-bug-fix
description: Reproduce and repair an authorized software defect, then verify the resulting candidate.
version: "1"
---

# Verified bug fix

Use this method when the user asks you to investigate and fix a software defect. It is guidance, not permission to read, edit, execute, publish, or send anything. Use only the current Task's authorized sources, Workspace, and listed tools.

1. **Understand the reported behavior.** Read the user's request and the relevant authorized project instructions and source. Identify the affected entry point, input, expected behavior, and observed behavior. Separate what you actually saw from a hypothesis. If an Issue or fixed revision is available through an authorized tool, verify the exact source and retain its identity; do not infer authorization for another repository or an external write.
2. **Reproduce before changing the fix.** In the authorized isolated baseline, exercise the reported behavior, or write and run an appropriate regression test from that behavior. Record the observed failure and baseline identity before editing the fix. Discover the project and test command from available project material; the user does not need to supply a function name or a test command. A build failure, missing dependency, network error, skipped or absent test is not a reproduced defect. If reproduction or the required environment is unavailable, continue any independently authorized investigation and clearly report the missing proof; do not claim a verified repair.
3. **Fix the cause in the authorized candidate.** Inspect the relevant implementation and related behavior before choosing a change. Repair the cause with a coherent, bounded change and preserve neighboring behavior. Do not widen the task or its permissions, or read a reviewer-only answer or independent holdout. Use the current Workspace revision and any required approvals; publication or sharing requires authorization for that actual action.
4. **Verify the final candidate.** Run the relevant regression against the final candidate and, where supported, compare the same test and environment with the fixed baseline. Run appropriate neighboring checks and exercise the real user entry point when an authorized runner is available. Bind claims to the actual candidate and returned execution evidence: a shell exit code, source inspection, fixture, or an earlier candidate is not proof of a broader result. If requirements or the candidate change, re-evaluate the affected checks. Report unsupported or unavailable checks as unverified.
5. **Return the result in the original conversation.** Say what changed, what was actually verified against which candidate, and what remains unverified or blocked. Provide the authorized candidate or evidence links that exist. A red/green test establishes its observed result, not by itself that every business requirement is satisfied; do not present an independent holdout as having run unless it actually did.
