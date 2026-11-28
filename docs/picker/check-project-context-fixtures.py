#!/usr/bin/env python3
"""Offline oracle for PK-C1 synthetic examples. Never imported by Eyrie."""

import json
from pathlib import Path


def merge(request, project):
    if request is None:
        return project
    if project is None:
        return request
    return [value for value in request if value in project]


def cap(offerings, maximum):
    suggestions = [o for o in offerings if o.get("installed") is False]
    kept, counts = set(), {}
    for o in sorted(suggestions, key=lambda o: -o["fit_score"]):
        host = o["host"]
        if counts.get(host, 0) < maximum:
            kept.add(o["id"])
            counts[host] = counts.get(host, 0) + 1
    return [o for o in offerings if o not in suggestions or o["id"] in kept]


def evaluate(data, case, cap_first=False):
    request = case["request"]
    result = {"state": "unscoped", "eligible_before_cap": [], "candidates_after_cap": []}

    def stop(state, code):
        result.update(state=state, reason_code=code)
        return result

    if request.get("models") == []:
        return stop("invalid", "invalid_models")
    project_id = request.get("project_id")
    policy = dict(surfaces=None, models=None, only_plans=None)
    if project_id is not None:
        if project_id not in data["projects"]:
            return stop("unknown", "unknown_project")
        matches = [b for b in data["bindings"] if b["binding_ref"] in case["binding_matches"]]
        if not matches:
            return stop("unknown", "missing_binding")
        if len(matches) != 1 or matches[0]["project_id"] != project_id:
            return stop("ambiguous", "ambiguous_binding")
        binding = matches[0]
        policy = binding["policy"]
        if not all(field in policy for field in ("surfaces", "models", "only_plans")):
            return stop("unknown", "missing_policy")
        if request.get("workspace", binding["workspace"]) != binding["workspace"]:
            return stop("unknown", "workspace_conflict")
        if any(binding.get(field, 0) <= 0 for field in ("default_timeout_seconds", "max_timeout_seconds")):
            return stop("unknown", "missing_limits")
        timeout = request.get("timeout_seconds", binding["default_timeout_seconds"])
        if timeout <= 0:
            return stop("invalid", "invalid_limits")
        result.update(
            timeout_seconds=min(timeout, binding["max_timeout_seconds"]),
            require_usage=request.get("require_usage", False) or binding["require_usage"],
            cancel_grace_seconds=10,
            receipt_timeout_seconds=5,
        )
    surfaces = merge(request.get("surfaces") or None, policy["surfaces"])
    models = merge(request.get("models"), policy["models"])
    plans = merge(request.get("only_plans"), policy["only_plans"])

    def eligible(o):
        if surfaces is not None and o["surface"] not in surfaces:
            return False
        if models is not None and o["model"] not in models:
            return False
        if plans is None or o["surface"] == "local":
            return True
        if o["plans"]:
            return any(p in plans for p in o["plans"])
        return not o["api"] or "API (pay per use)" in plans

    offerings = data["offerings"]
    maximum = data["max_local_candidates_per_host"]
    if cap_first:
        offerings = cap(offerings, maximum)
    survivors = [o for o in offerings if eligible(o)]
    result["eligible_before_cap"] = [o["id"] for o in survivors]
    result["candidates_after_cap"] = [o["id"] for o in cap(survivors, maximum)]
    if project_id is not None:
        if not survivors:
            return stop("restricted", "project_restricted")
        result["state"] = "allowed"
    return result


def main():
    data = json.loads(Path(__file__).with_name("project-context-fixtures.json").read_text())
    assert data["contract"] == "PK-C1-proposal" and data["synthetic"] is True
    assert len({o["id"] for o in data["offerings"]}) == len(data["offerings"])
    assert len({b["binding_ref"] for b in data["bindings"]}) == len(data["bindings"])
    assert len({c["id"] for c in data["cases"]}) == len(data["cases"])
    refs = {b["binding_ref"] for b in data["bindings"]}
    for case in data["cases"]:
        assert set(case["binding_matches"]) <= refs, case["id"]
        actual = evaluate(data, case)
        assert actual == case["expected"], f'{case["id"]}: {actual} != {case["expected"]}'
    states = {c["expected"]["state"] for c in data["cases"]}
    assert states == {"allowed", "restricted", "unknown", "ambiguous", "unscoped", "invalid"}
    case = next(c for c in data["cases"] if c["id"] == "project-eligibility-before-host-cap")
    assert evaluate(data, case, cap_first=True)["candidates_after_cap"] != case["expected"]["candidates_after_cap"]
    print(f'PASS: {len(data["cases"])} synthetic cases; six outcomes; cap-first ordering fails the cap example')


if __name__ == "__main__":
    main()
