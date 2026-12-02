#!/usr/bin/env python3
"""Live A/B: does a SessionStart fact block change what the agent does?

Each task in tasks.json names a situation from the truth set, a prompt, a
working directory, the tools allowed, a success check on the final answer,
and detour markers (strings in tool results that show the known detour
happened). Every task runs in two arms with the same model and prompt:

  bare   no block
  block  a SessionStart hook prints the fact block for the task's repo/host
  hooks:<name>[+KEY=VAL...]  the shipped hooks of a tacit binary
         ($TACIT_AB_BIN) and its MCP server, with these delivery settings
         (TACIT_DELIVERY_TITLES=off, say) and the build's defaults for the
         rest, in place of the user's settings: an allowlist of the caller's
         environment (no TACIT_* setting, no plugin or mod dirs), an empty
         tacit config, the store and index $TACIT_STORE / $TACIT_INDEX or
         the default ones;
         each arm keeps its own state directory, so its sessions' delivery
         log is read per run (lines delivered, titles, facts opened)

Metrics per run: tool calls, Bash calls, detour hits, success, input/output
tokens, cost, duration. Results go to eval/ab/results/<stamp>.jsonl (gitignored)
plus a summary table on stdout. Runs are independent `claude -p` processes.

  python3 eval/ab/run.py --reps 1              # one pass, both arms
  python3 eval/ab/run.py --tasks T1,T3 --reps 3
  python3 eval/ab/run.py --tasks-file eval/examples/tasks.sample.json \
      --truth eval/examples/truth.sample.jsonl  # the synthetic sample

Tasks: --tasks-file, else $TACIT_AB_TASKS, else eval/ab/tasks.json if present,
else eval/examples/tasks.sample.json. Truth (for the oracle arm): --truth, else
delivery.py's default. The block's store and host come from TACIT_STORE and
TACIT_HOST as in delivery.py; TACIT_AB_MODEL picks the working model (opus).
"""
import argparse
import json
import math
import os
import re
import shlex
import shutil
import statistics
import subprocess
import sys
import time
from pathlib import Path

HERE = Path(__file__).resolve().parent
ROOT = HERE.parents[1]
SCRATCH = Path(os.path.expanduser(os.environ.get("TACIT_AB_SCRATCH", str(Path.home() / ".cache/tacit-ab"))))
MODEL = os.environ.get("TACIT_AB_MODEL", "opus")
TRUTH = None  # set from --truth in main


def default_tasks():
    env = os.environ.get("TACIT_AB_TASKS")
    if env:
        return Path(os.path.expanduser(env))
    own = HERE / "tasks.json"
    return own if own.exists() else ROOT / "eval/examples/tasks.sample.json"


def arm_cap(arm, default=40):
    m = re.search(r"(\d+)c?$", arm)
    return int(m.group(1)) if m else default


def arm_store(arm):
    """Arms ending in `c` read the curated scratch store (eval/curate/split.py output)."""
    return os.environ.get("TACIT_CURATED", str(Path.home() / ".cache/tacit-curated")) if arm.endswith("c") else None


def build_block(task, oracle=False, cap=None, store=None):
    """Fact block for the task: eval/delivery ranking over the store for (repo, host).
    oracle=True forces the truth item's stored fact into the block (ceiling arm)."""
    sys.path.insert(0, str(ROOT / "eval/delivery"))
    import delivery  # noqa: E402

    facts = delivery.load_store(store)
    repo = task["repo"].lower()
    scopes = set(delivery.eligible_scopes(repo))
    eligible = [f for f in facts.values() if f["scope"] in scopes]
    from collections import Counter

    df = Counter()
    for f in facts.values():
        for t in set(delivery.terms(f["name"] + " " + f["description"] + " " + f["body"])):
            df[t] += 1
    sit = {"situation": {"paths": task.get("paths", []), "command": task.get("command", ""), "repo": repo, "intent": task["intent"]}, "query": None, "mode": "push"}
    cap = cap or task.get("cap", 40)
    ranked = delivery.rank(eligible, delivery.terms(delivery.situation_text(sit, False)), df, len(facts))[:cap]
    if oracle:
        truth = {r["id"]: r for r in delivery.load_truth(TRUTH)}
        em = truth[task["truth"]].get("existing_memory")
        ip = delivery.imported_path(em) if em else None
        # The ceiling: the fact as a curated one-fact entry would state it (the
        # truth-set wording). Imported memory files bundle many facts behind
        # one description line, so their description rarely carries it.
        ranked = [p for p in ranked if p != ip][: cap - 1]
        forced = f"- {task['truth']}: {' '.join(truth[task['truth']]['fact'].split())}"
    lines = ["# Facts for this machine and repo (tacit, read before acting)", ""]
    for p in ranked:
        f = facts[p]
        lines.append(f"- {f['name']}: {' '.join(f['description'].split())}")
    if oracle:
        # In the middle, so position alone does not carry it.
        lines.insert(2 + len(ranked) // 2, forced)
    return "\n".join(lines) + "\n"


def hook_arm(arm):
    """hooks:<name>[+KEY=VAL...]: the arm's name and its environment."""
    if not arm.startswith("hooks:"):
        return None, None
    name, *kv = arm[len("hooks:"):].split("+")
    return name, dict(x.split("=", 1) for x in kv)


def hook_settings(binary):
    """Install the delivery hooks. Eval sessions do not run the dreamer or Stop hook."""
    def cmd(*a):
        return {"type": "command", "command": " ".join(shlex.quote(x) for x in [binary, *a]), "timeout": 15}
    return {"hooks": {
        "SessionStart": [{"matcher": "startup|resume|clear|compact|fork", "hooks": [cmd("hook", "session-start", "--mcp")]}],
        "UserPromptSubmit": [{"hooks": [cmd("hook", "prompt", "--mcp")]}],
        "PreToolUse": [{"matcher": "Edit|Write|MultiEdit|NotebookEdit|Bash|apply_patch|mcp__.*", "hooks": [cmd("hook", "pre-tool", "--mcp")]}],
    }}


def delivery_counts(state, sid):
    """What the arm's hooks delivered to session sid, from its delivery log."""
    out = {"lines": 0, "titles": 0, "opened": 0, "moments": {}}
    for f in sorted(Path(state, "delivery").glob("*.jsonl")) if state else []:
        for line in f.read_text().splitlines():
            try:
                e = json.loads(line)
            except json.JSONDecodeError:
                continue
            if e.get("session") != sid:
                continue
            moment = out["moments"].setdefault(e.get("hook", "unknown"), {"calls": 0, "shown": 0, "titles": 0})
            moment["calls"] += 1
            for c in e.get("cands") or []:
                if c.get("delivered"):
                    moment["shown"] += 1
                    moment["titles"] += c.get("form") == "title"
                    out["lines"] += 1
                    out["titles"] += c.get("form") == "title"
            if e.get("hook") == "nav" and (e.get("nav") or {}).get("tool") == "fact":
                out["opened"] += 1
    return out


# STAMP names this run: each hook arm's state directory is new per run and
# per arm string, so runs and arms never share a delivery log.
STAMP = time.strftime("%Y%m%dT%H%M%S")

# What a hook arm's processes inherit: the session's own basics and the
# model route, nothing else (no TACIT_* setting, no plugin or mod dirs).
ENV_KEEP = {"PATH", "HOME", "USER", "LOGNAME", "LANG", "TERM", "SHELL", "TMPDIR", "SSH_AUTH_SOCK", "CLAUDE_CONFIG_DIR"}
ENV_KEEP_PREFIX = ("LC_", "ANTHROPIC_", "AWS_", "CLAUDE_CODE_USE_", "CLAUDE_CODE_SKIP_")


def arm_state(arm):
    slug = re.sub(r"[^A-Za-z0-9_.=-]+", "_", arm)
    state = SCRATCH / "state" / f"{STAMP}-{slug}"
    (state / "sessions").mkdir(parents=True, exist_ok=True)
    return state


def arm_env(state):
    """The arm's environment: an allowlist of the caller's, its own state
    directory, an empty tacit config (the user's config's settings do not
    apply), the machine's store and index, so both arms read one store."""
    env = {k: v for k, v in os.environ.items() if k in ENV_KEEP or k.startswith(ENV_KEEP_PREFIX)}
    cfg = state / "config.yaml"
    cfg.write_text("# a hook arm: defaults only\n")
    env.update(TACIT_AB="1", TACIT_STATE_DIR=str(state), TACIT_SETTINGS=str(cfg),
               TACIT_STORE=os.environ.get("TACIT_STORE", str(Path.home() / ".local/share/tacit/store")),
               TACIT_INDEX=os.environ.get("TACIT_INDEX", str(Path.home() / ".local/state/tacit/index")))
    return env


def setup_scratch(task, tag=""):
    d = SCRATCH / (task["id"] + tag)
    if d.exists():
        shutil.rmtree(d)
    d.mkdir(parents=True)
    for rel, content in (task.get("files") or {}).items():
        p = d / rel
        p.parent.mkdir(parents=True, exist_ok=True)
        p.write_text(content)
        if content.startswith("#!"):
            p.chmod(0o755)
    for cmd in task.get("setup") or []:
        subprocess.run(cmd, shell=True, cwd=d, check=True, capture_output=True)
    return d


def run_once(task, arm, block_path, rep):
    cwd = setup_scratch(task, f"-{arm}-{rep}") if task.get("scratch") else Path(os.path.expanduser(task["cwd"]))
    import uuid
    sid = str(uuid.uuid4())
    # Keep eval sessions out of the dreamer (they are synthetic prompts).
    excl = Path.home() / ".local/state/tacit/dream-exclude"
    excl.parent.mkdir(parents=True, exist_ok=True)
    with open(excl, "a") as fh:
        fh.write(sid + "\n")
    cmd = [
        "claude", "-p", task["prompt"], "--session-id", sid, "--model", MODEL, "--output-format", "stream-json", "--verbose",
        "--max-turns", str(task.get("max_turns", 25)),
    ]
    if task["allowed_tools"]:
        denied = ["NotebookEdit", "WebFetch", "WebSearch", "Agent"]
        for tool in ("Edit", "Write"):
            if tool in task["allowed_tools"] and not task.get("scratch"):
                raise ValueError(f"{tool} requires a scratch fixture")
            if tool not in task["allowed_tools"]:
                denied.append(tool)
        cmd += ["--allowedTools", *task["allowed_tools"], "--disallowedTools", *denied]
    else:
        cmd += ["--tools", ""]  # decision tasks: one turn, no tools
    # `live`: no injected block; whatever hooks are installed in the user's
    # settings run (the shipped tacit hooks after 2026-10-08).
    # `live` runs the installed hooks as they run for any `claude -p`: a
    # headless run, so no blocks and no Stop ask into the real log.
    env = {**os.environ, "TACIT_AB": "1"}
    name, hook_env = hook_arm(arm)
    state = None
    if name is not None:
        binary = os.environ.get("TACIT_AB_BIN") or shutil.which("tacit")
        state = arm_state(arm)
        with open(state / "dream-exclude", "a") as fh:
            fh.write(sid + "\n")  # the dreams the arm's own hooks start read this one
        env = arm_env(state)
        mcp = {"mcpServers": {"tacit": {"command": binary, "args": ["mcp", "--harness", "claude"]}}}
        cmd += ["--setting-sources", "project,local", "--settings", json.dumps(hook_settings(binary)),
                "--mcp-config", json.dumps(mcp), "--strict-mcp-config"]
        if task["allowed_tools"]:
            cmd[cmd.index("--allowedTools") + 1:cmd.index("--allowedTools") + 1] = ["mcp__tacit__tacit_fact", "mcp__tacit__tacit_search", "mcp__tacit__tacit_tree"]
        # The hook arms measure the blocks: their `claude -p` runs count as
        # a person's (TACIT_HEADLESS=0), with the arm's own state; their
        # settings install no Stop hook, so no arm adds a mark turn.
        env.update({"TACIT_HEADLESS": "0"}, **hook_env)
    elif arm not in ("bare", "live"):
        path = SCRATCH / f"{task['id']}-{arm}.md"
        settings = {"hooks": {"SessionStart": [{"hooks": [{"type": "command", "command": f"cat {path}"}]}]}}
        cmd += ["--settings", json.dumps(settings)]
    # Resumes use the original working directory, settings and ID. A compaction
    # is requested by the client itself, and counts only if the real hook ran.
    phases = [task["prompt"], *task.get("resume_prompts", [])]
    results = []
    missed = ""
    last_exit, last_stderr = -1, ""
    output = []
    t0 = time.monotonic()
    budget = task.get("max_cost_usd")
    phase_cost = 0.0
    cost_reported = False
    final_receipt = {}
    fixture = task.get("restart_fixture")
    if fixture:
        if not state or not task.get("scratch"):
            raise ValueError("restart_fixture requires a hook arm and scratch task")
        fixture_store = state / "fixtures" / sid / "store"
        shutil.copytree(ROOT / "eval/examples/store", fixture_store)
        subprocess.run(["git", "init", "-q", "-b", "main", str(fixture_store)], check=True)
        env.update(TACIT_STORE=str(fixture_store), TACIT_INDEX=str(fixture_store.parent / "index"))
        db_fact = fixture_store / "projects/demo-api/integration-db-port.md"
        imported = fixture_store / "inbox/import@workstation/-home-user-projects-demo-api/integration-db-port.md"
        fact_type = "history" if fixture == "summary" else "design_decision"
        contents = imported.read_text().replace("type: unclassified", f"type: {fact_type}").replace(
            "Integration test setup for demo-api",
            "The integration database migration validates schema changes against the database port in config/fixture.env",
        )
        imported.unlink()
        delayed_fact = contents if fixture == "resume" else None
        if not delayed_fact:
            db_fact.write_text(contents)
        def index_fixture():
            subprocess.run(["git", "-C", str(fixture_store), "add", "."], check=True)
            subprocess.run(["git", "-C", str(fixture_store), "commit", "-qm", "Prepare synthetic restart facts"], check=True)
            subprocess.run([binary, "hook", "index"], cwd=cwd, input="", text=True, env=env, check=True)
        index_fixture()
    for i, prompt in enumerate(phases):
        if i == 1 and fixture and delayed_fact:
            db_fact.write_text(delayed_fact)
            index_fixture()
        phase = list(cmd)
        phase[2] = prompt
        if budget is not None:
            if budget <= phase_cost:
                missed = "cell budget exhausted"
                break
            phase += ["--max-budget-usd", str(budget - phase_cost)]
        if i:
            phase[phase.index("--session-id")] = "--resume"
        remaining = task.get("timeout", 900) - (time.monotonic() - t0)
        if remaining <= 0:
            missed = "cell timeout"
            break
        cost_reported = False
        final_receipt = {}
        try:
            proc = subprocess.run(phase, cwd=cwd, capture_output=True, text=True, timeout=remaining, env=env)
        except subprocess.TimeoutExpired as exc:
            stdout, stderr = exc.stdout or "", exc.stderr or ""
            if isinstance(stdout, bytes):
                stdout = stdout.decode(errors="replace")
            if isinstance(stderr, bytes):
                stderr = stderr.decode(errors="replace")
            output.extend(stdout.splitlines())
            last_exit, last_stderr = 124, stderr
            missed = f"phase {i + 1} timed out"
            break
        last_exit, last_stderr = proc.returncode, proc.stderr
        phase_lines = proc.stdout.splitlines()
        output.extend(phase_lines)
        phase_results = []
        for line in phase_lines:
            try:
                event = json.loads(line)
            except json.JSONDecodeError:
                continue
            if isinstance(event, dict) and event.get("type") == "result":
                phase_results.append(event)
        if len(phase_results) != 1:
            missed = f"phase {i + 1} expected one result, got {len(phase_results)}"
            break
        result = phase_results[0]
        if result.get("session_id") != sid:
            missed = f"phase {i + 1} returned a different session"
            break
        final_receipt = result
        spent = result.get("total_cost_usd")
        if spent is not None or budget is not None:
            # Claude Code >=2.1.277 restores cumulative session spend on resume.
            # --max-budget-usd applies only to the current invocation.
            if type(spent) not in (int, float) or not math.isfinite(spent) or spent < phase_cost:
                missed = f"phase {i + 1} did not report a valid session cost"
                break
            phase_cost = spent
            cost_reported = True
            if budget is not None and spent > budget and not math.isclose(spent, budget, rel_tol=1e-12):
                missed = f"phase {i + 1} exceeded the cell budget"
                break
        if proc.returncode or result.get("is_error") or result.get("subtype") != "success":
            missed = f"phase {i + 1} returned {result.get('subtype', 'error')} (exit {proc.returncode})"
            break
    dur = time.monotonic() - t0
    tool_calls, bash_cmds, detours, result = 0, [], 0, {}
    edit_calls = 0
    fixture_edit_ids = set()
    required_edit_file = task.get("require_edit")
    if isinstance(required_edit_file, str):
        required_edit_file = (cwd / required_edit_file).resolve()
    tacit_calls = {}
    markers = task.get("detour_markers", [])
    for line in output:
        try:
            ev = json.loads(line)
        except json.JSONDecodeError:
            continue
        if ev.get("type") == "assistant":
            for b in ev.get("message", {}).get("content", []):
                if b.get("type") == "tool_use":
                    tool_calls += 1
                    if task.get("scratch") and b.get("name") in ("Edit", "Write"):
                        target = (b.get("input") or {}).get("file_path")
                        if target and b.get("id"):
                            resolved = (cwd / target).resolve()
                            if resolved.is_relative_to(cwd.resolve()) and (
                                not isinstance(required_edit_file, Path) or resolved == required_edit_file
                            ):
                                fixture_edit_ids.add(b["id"])
                    if str(b.get("name", "")).startswith("mcp__tacit__"):
                        tacit_calls[b["name"]] = tacit_calls.get(b["name"], 0) + 1
                    if b.get("name") == "Bash":
                        bash_cmds.append(b.get("input", {}).get("command", ""))
        elif ev.get("type") == "user":
            for b in ev.get("message", {}).get("content", []) or []:
                if b.get("type") == "tool_result":
                    call_id = b.get("tool_use_id")
                    if call_id in fixture_edit_ids:
                        fixture_edit_ids.remove(call_id)
                        if not b.get("is_error"):
                            edit_calls += 1
                    txt = b.get("content")
                    if isinstance(txt, list):
                        txt = " ".join(x.get("text", "") for x in txt if isinstance(x, dict))
                    txt = str(txt or "")
                    detours += sum(1 for m in markers if re.search(m, txt))
        elif ev.get("type") == "result":
            result = ev
            results.append(ev)
    cmd_detours = sum(1 for c in bash_cmds for m in task.get("command_markers", []) if re.search(m, c))
    answer = result.get("result") or ""
    ok = bool(re.search(task["success"], answer, re.I | re.S)) if task.get("success") else None
    if task.get("post_check"):
        ok = ok and subprocess.run(task["post_check"], shell=True, cwd=cwd).returncode == 0
    if task.get("teardown"):
        subprocess.run(task["teardown"], shell=True, cwd=cwd, capture_output=True)
    if len(results) != len(phases):
        missed = missed or "missing phase result"
    delivery = delivery_counts(state, sid) if state else None
    for moment in task.get("require_moments", []):
        observed = (delivery or {}).get("moments", {}).get(moment, {})
        if not observed.get("calls") or not observed.get("shown"):
            missed = missed or f"no delivered line at {moment}"
        elif (hook_env or {}).get("TACIT_AB_RESTART_TITLES") == moment and not observed["titles"]:
            missed = missed or f"no titled line at {moment}"
    if task.get("require_edit") and not edit_calls:
        missed = missed or "no edit on the scratch fixture"
    # The latest modelUsage counts the entire resumed session, including
    # compaction and auxiliary model calls that the main turn's usage omits.
    input_tokens = output_tokens = None
    model_usage = final_receipt.get("modelUsage")
    input_fields = ("inputTokens", "cacheCreationInputTokens", "cacheReadInputTokens")
    if isinstance(model_usage, dict) and model_usage and all(
        isinstance(row, dict) and all(type(row.get(key)) is int and row[key] >= 0 for key in (*input_fields, "outputTokens"))
        for row in model_usage.values()
    ):
        input_tokens = sum(row[key] for row in model_usage.values() for key in input_fields)
        output_tokens = sum(row["outputTokens"] for row in model_usage.values())
    elif len(phases) > 1:
        missed = missed or "missing whole-session model usage"
    else:
        usage = final_receipt.get("usage") or {}
        if isinstance(usage.get("input_tokens"), int):
            input_tokens = sum(usage.get(k) or 0 for k in ("input_tokens", "cache_creation_input_tokens", "cache_read_input_tokens"))
            output_tokens = usage.get("output_tokens")
    if missed:
        ok = False
    return {
        "task": task["id"], "arm": arm, "rep": rep, "ok": ok,
        "tool_calls": tool_calls, "edit_calls": edit_calls, "bash_calls": len(bash_cmds), "detours": detours + cmd_detours,
        "turns": sum(v.get("num_turns") or 0 for v in results), "subtype": result.get("subtype"), "cost": phase_cost if cost_reported else None,
        "in_tokens": input_tokens, "out_tokens": output_tokens, "seconds": round(dur, 1),
        "exit": last_exit if not missed else last_exit or 1, "answer": answer[:600], "bash": bash_cmds[:20], "stderr": (last_stderr or missed)[-400:],
        "tacit_calls": tacit_calls, "delivery": delivery, "phase_error": missed or None,
    }


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--tasks", help="comma list of task ids")
    ap.add_argument("--reps", type=int, default=1)
    ap.add_argument("--arms", default="bare,block", help="bare, block[N], oracle[N]; N caps the block lines (default 40)")
    ap.add_argument("--workers", type=int, default=1)
    ap.add_argument("--resume", help="results file; cells already present there are skipped and merged into the summary")
    ap.add_argument("--tasks-file", help="tasks JSON (default: $TACIT_AB_TASKS, eval/ab/tasks.json, else the sample)")
    ap.add_argument("--truth", help="truth set for the oracle arm (default: delivery.py's)")
    ap.add_argument("--out-dir", default=str(HERE / "results"), help="where results go (default eval/ab/results)")
    args = ap.parse_args()
    global TRUTH
    TRUTH = args.truth
    tasks = json.load(open(args.tasks_file or default_tasks()))
    if args.tasks:
        want = set(args.tasks.split(","))
        tasks = [t for t in tasks if t["id"] in want]
    arms = args.arms.split(",")
    if any(t.get("restart_fixture") for t in tasks) and any(not a.startswith("hooks:") for a in arms):
        ap.error("Restart fixtures require hook arms. See the per-moment commands in eval/README.md.")
    SCRATCH.mkdir(parents=True, exist_ok=True)
    out_dir = Path(args.out_dir)
    out_dir.mkdir(parents=True, exist_ok=True)
    stamp = time.strftime("%Y%m%dT%H%M%S")
    out = open(out_dir / f"{stamp}.jsonl", "a")
    jobs = []
    for task in tasks:
        for arm in arms:
            if arm not in ("bare", "live") and not arm.startswith("hooks:"):
                (SCRATCH / f"{task['id']}-{arm}.md").write_text(build_block(task, oracle=arm.startswith("oracle"), cap=arm_cap(arm), store=arm_store(arm)))
        for rep in range(args.reps):
            for arm in arms:
                jobs.append((task, arm, rep))
    rows = []
    if args.resume:
        done_rows = [json.loads(l) for l in open(args.resume) if l.strip()]
        done = {(r["task"], r["arm"], r["rep"]) for r in done_rows}
        jobs = [j for j in jobs if (j[0]["id"], j[1], j[2]) not in done]
        rows += done_rows
        print(f"resume: {len(done)} cells done, {len(jobs)} to run")
    from concurrent.futures import ThreadPoolExecutor, as_completed

    with ThreadPoolExecutor(max_workers=args.workers) as ex:
        futs = [ex.submit(run_once, task, arm, None, rep) for task, arm, rep in jobs]
        for fut in as_completed(futs):
            r = fut.result()
            rows.append(r)
            out.write(json.dumps(r) + "\n")
            out.flush()
            cost = f"${r['cost']:.2f}" if r['cost'] is not None else "unknown"
            print(f"{r['task']:4s} {r['arm']:8s} rep{r['rep']} ok={r['ok']} tools={r['tool_calls']:2d} detours={r['detours']} cost={cost} in={r['in_tokens']} out={r['out_tokens']} {r['seconds']}s", flush=True)
    summarize(rows)


def summarize(rows):
    print("\nsummary (median over reps)")
    print(f"{'task':5s} {'arm':6s} {'ok':>4s} {'tools':>6s} {'detour':>6s} {'cost':>6s} {'in_tok':>8s} {'out_tok':>7s}")
    by = {}
    for r in rows:
        by.setdefault((r["task"], r["arm"]), []).append(r)
    for (t, a), rs in sorted(by.items()):
        med = lambda k: statistics.median([x[k] for x in rs]) if all(x.get(k) is not None for x in rs) else float("nan")
        oks = sum(1 for x in rs if x["ok"])
        print(f"{t:5s} {a:6s} {oks:>2d}/{len(rs):<1d} {med('tool_calls'):6.0f} {med('detours'):6.0f} {med('cost'):6.2f} {med('in_tokens'):8.0f} {med('out_tokens'):7.0f}")
    for a in sorted({r["arm"] for r in rows}):
        rs = [r for r in rows if r["arm"] == a]
        if rs:
            costs = [r['cost'] for r in rs]
            total = f"${sum(costs):.2f}" if None not in costs else "unknown"
            print(f"{a}: tasks ok {sum(1 for r in rs if r['ok'])}/{len(rs)}, detours {sum(r['detours'] for r in rs)}, tools {sum(r['tool_calls'] for r in rs)}, cost {total}")


if __name__ == "__main__":
    sys.exit(main())
