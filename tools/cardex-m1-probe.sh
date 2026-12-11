#!/bin/sh
# Use --sessions-dir with --classify-only or --usage-by-class for aggregate
# results, or --manager-thread for confirmed management usage.
exec python3 -I -B - "$@" 2>/dev/null <<'PY'
import argparse
from collections import Counter, defaultdict
from datetime import datetime, timezone
import hashlib
import json
import os
from pathlib import Path
import re
import sqlite3
import stat
import sys

UTC = timezone.utc
KINDS = ("new_thread", "post_compaction", "stable_thread", "unknown_boundary")
USAGE = ("input_tokens", "cached_input_tokens", "output_tokens")
THREAD_ID = r"[0-9a-f]{8}(?:-[0-9a-f]{4}){3}-[0-9a-f]{12}"
ROLLOUT = re.compile(r"rollout-\d{4}-\d\d-\d\dT\d\d-\d\d-\d\d-("
                     + THREAD_ID + r")\.jsonl\Z")
DATE_DIR = re.compile(r"\d{4}/\d\d/\d\d\Z")
FRACTION = re.compile(r"(\.\d{6})\d+(?=Z$|[+-]\d\d:\d\d$)")
CARD_PROMPT = re.compile(r"你在做一张 (?:backlog|design|dev|normalize|plan|ranking|"
                         r"rebase|repair|replan|research|review|skeleton|spike) 卡[：。]")
ORIGINATORS = ("codex_cli_rs", "codex_exec", "codex_tui", "codex_vscode")
SOURCES = ("cli", "exec", "vscode", "mcp", "unknown")
ORIGINATOR_HINTS = ORIGINATORS + ("codex_sdk_ts", "codex_app", "codex_desktop", "Codex Desktop")
SOURCE_HINTS = SOURCES + ("codex", "chatgpt", "atlas", "desktop", "app", "app-server")


def timestamp(s):
    if not isinstance(s, str):
        return None
    try:
        s = FRACTION.sub(r"\1", s)
        d = datetime.fromisoformat(s[:-1] + "+00:00" if s.endswith("Z") else s)
        return d.astimezone(UTC) if d.tzinfo else None
    except (ValueError, OverflowError):
        return None


def safe_file(p):
    # Refuse symlinks anywhere in the requested path, and refuse hard links.
    for parent in reversed(p.parents):
        if not stat.S_ISDIR(parent.lstat().st_mode):
            raise ValueError
    info = p.lstat()
    if not stat.S_ISREG(info.st_mode) or info.st_nlink != 1:
        raise ValueError
    return info


def fingerprint(info):
    return info.st_dev, info.st_ino, info.st_size, info.st_mtime_ns, info.st_ctime_ns


def obj(x):
    return x if isinstance(x, dict) else {}


def usage(info, key):
    vals = tuple(obj(info.get(key)).get(k) for k in USAGE)
    if all(type(x) is int and x >= 0 for x in vals) and vals[1] <= vals[0]:
        return vals
    return None


def prompt_flags(text):
    prefix = text[:4096].lstrip()
    card = bool(CARD_PROMPT.match(prefix[:256]))
    wake = bool(re.match(r"owner-only\r?\n|question_id:|\d+ CardeX (?:nodes:|questions \()", prefix))
    if re.match(r'\{\s*"id"\s*:', prefix):
        wake = wake or bool(re.search(r'"next_command"\s*:\s*"cardex --json (?:question|card) show ', prefix))
    return card, wake


def scan(path, measure=True):
    rows, diag = [], Counter()
    meta, prompt, fallback = {}, None, None
    previous, turn = None, None
    first, fresh, compacted = True, False, False
    before = fingerprint(safe_file(path))
    with os.fdopen(os.open(path, os.O_RDONLY | os.O_NOFOLLOW), "rb") as f:
        if fingerprint(os.fstat(f.fileno())) != before:
            raise ValueError
        for index, line in enumerate(f):
            try:
                record = obj(json.loads(line))
            except (ValueError, RecursionError):
                diag["malformed_lines"] += 1
                if turn:
                    turn["bad"] = True
                previous, fresh = None, False
                continue
            typ = record.get("type")
            payload = obj(record.get("payload"))
            event = payload.get("type") if typ == "event_msg" else None
            if typ == "session_meta" and index == 0:
                meta = {k: payload.get(k) for k in ("originator", "source", "cwd", "cli_version")}
                meta["has_instructions"] = "instructions" in payload or "base_instructions" in payload
                fresh = not (payload.get("forked_from_id") or payload.get("parent_thread_id"))
            elif event == "user_message" and prompt is None:
                msg = payload.get("message")
                if isinstance(msg, str):
                    prompt = prompt_flags(msg)
            elif typ == "response_item" and fallback is None and payload.get("role") == "user":
                content = payload.get("content")
                if isinstance(content, list):
                    text = next((obj(p)["text"] for p in content
                                 if obj(p).get("type") == "input_text" and
                                 isinstance(obj(p).get("text"), str)), "")
                    prefix = text[:256].lstrip()
                    if prefix and not prefix.startswith(("<environment_context>", "# AGENTS.md")):
                        fallback = prompt_flags(text)
            elif typ == "compacted" or event == "context_compacted":
                compacted = True
            elif event in ("task_started", "turn_started"):
                if turn:
                    rows.append((turn["at"], turn["kind"], None))
                    previous = None
                group = ("post_compaction" if compacted else "new_thread" if first and fresh
                         else "unknown_boundary" if first else "stable_thread")
                turn = dict(at=timestamp(record.get("timestamp")), kind=group,
                            values=[0, 0, 0], seen=False, bad=False)
                first = compacted = False
            elif measure and event == "token_count":
                info = obj(payload.get("info"))
                if not info:  # Rate-limit-only records repeat no usage.
                    continue
                total = usage(info, "total_token_usage")
                last = usage(info, "last_token_usage")
                # Repeated snapshots do not add usage; without a baseline,
                # trust the first total only when it equals the last response.
                delta = (tuple(x - y for x, y in zip(total, previous))
                         if total is not None and previous is not None else
                         last if total is not None and last == total else None)
                valid = delta is not None and min(delta) >= 0 and delta[1] <= delta[0]
                if turn:
                    if valid:
                        turn["values"] = [x + y for x, y in zip(turn["values"], delta)]
                        turn["seen"] = True
                    else:
                        turn["bad"] = True
                previous = total
            elif event in ("task_complete", "turn_complete", "turn_aborted", "task_aborted"):
                end = timestamp(record.get("timestamp"))
                vals = None
                if turn is None:
                    rows.append((end, "unknown_boundary", None))
                    first = False
                else:
                    complete = event in ("task_complete", "turn_complete")
                    vals = turn["values"] if complete and turn["seen"] and not turn["bad"] else None
                    rows.append((turn["at"], turn["kind"], vals))
                if vals is None:
                    previous = None
                turn = None
        if turn:
            rows.append((turn["at"], turn["kind"], None))
        if fingerprint(os.fstat(f.fileno())) != before:
            raise ValueError
    if fingerprint(safe_file(path)) != before:
        raise ValueError
    return rows, diag, meta, prompt or fallback or (False, False)


def clean_snapshot(path):
    checks = [fingerprint(safe_file(path))]
    for suffix in ("-wal", "-journal"):
        try:
            info = safe_file(Path(str(path) + suffix))
        except FileNotFoundError:
            checks.append(None)
            continue
        if info.st_size:
            raise ValueError
        checks.append(fingerprint(info))
    return tuple(checks)


READS = """
SELECT CASE WHEN command IN ('wait','objective-show','card-list','card-show')
            THEN command ELSE 'other' END, sum(n) FROM mgmt_reads GROUP BY 1
"""
QUESTIONS = """
SELECT strftime('%Y-%m-%dT%H:00Z', json_extract(d.value, '$.at')),
       CASE WHEN q.kind IN ('freeze','reopen','breaker','budget','refusal','done',
                            'custom','manual_integration') THEN q.kind ELSE 'other' END,
       count(*)
FROM questions q, json_each(CASE WHEN json_valid(q.deliveries) THEN q.deliveries ELSE '[]' END) d
WHERE d.type = 'object' AND CAST(strftime('%s', json_extract(d.value, '$.at')) AS INT) >= ?
                        AND CAST(strftime('%s', json_extract(d.value, '$.at')) AS INT) < ?
GROUP BY 1,2
"""
# available_at on completed rows includes the existing 1s retry offset.
# This is an outbox-row time proxy, not a per-address receipt or model wake.
LIFECYCLE = """
SELECT strftime('%Y-%m-%dT%H:00Z', (available_at-1000)/1000, 'unixepoch'),
       CASE WHEN json_valid(event_key) THEN CASE WHEN json_extract(event_key,'$[1]')
            IN ('merged','needs_input','failed','rework_limit','channel_degraded')
            THEN json_extract(event_key,'$[1]') ELSE 'other' END ELSE 'other' END, count(*)
FROM lifecycle_outbox WHERE done=1 AND available_at-1000 >= ? AND available_at-1000 < ?
GROUP BY 1,2
"""


def sqlite_report(path, windows):
    before = clean_snapshot(path)
    reports = []
    if sqlite3.sqlite_version_info < (3, 22):
        raise ValueError
    with sqlite3.connect(path.as_uri() + "?mode=ro&immutable=1", uri=True) as db:
        try:
            values = list(db.execute(READS))
        except sqlite3.Error:
            values = None
        reports.append(("all_time", "reads_equivalent", values))
        for name, lo, hi in windows:
            seconds = (int(lo.timestamp()), int(hi.timestamp()))
            for label, query, scale in (("question_receipts", QUESTIONS, 1),
                                        ("lifecycle_done_proxy", LIFECYCLE, 1000)):
                try:
                    values = list(db.execute(query, tuple(t * scale for t in seconds)))
                except sqlite3.Error:
                    values = None
                reports.append((name, label, values))
    if clean_snapshot(path) != before:
        raise ValueError
    return reports


def absolute(path):
    p = Path(path).expanduser()
    if ".." in p.parts:
        raise ValueError
    return p.absolute()


def rollout_paths(root):
    # Do not recurse into symlinked date directories or non-rollout trees.
    def dated(directory, depth):
        for p in sorted(directory.iterdir()):
            if (depth in (0, 3) and ROLLOUT.fullmatch(p.name)):
                yield p
            elif depth < 3 and re.fullmatch(r"\d{4}" if depth == 0 else r"\d\d", p.name):
                if not p.is_symlink() and p.is_dir():
                    yield from dated(p, depth + 1)

    if not root.is_dir():
        raise ValueError
    yield from dated(root, 0)


def known(value, labels):
    return "missing" if value is None else value if value in labels else "other"


def classify(meta, prompt, worktree_roots, selected):
    origin = known(meta.get("originator"), ORIGINATORS)
    source = known(meta.get("source"), SOURCES)
    raw = meta.get("cwd")
    cwd = Path(raw) if isinstance(raw, str) and raw.startswith("/") else None
    worktree = cwd is not None and ".." not in cwd.parts and (
        any(p in cwd.parents for p in worktree_roots) or
        any(p.name == "cardex" and p.parent.name == "worktrees" for p in cwd.parents)
    )
    if selected:
        role = "manager_selection_conflict" if worktree or prompt else "manager_selected"
    elif worktree or prompt:
        role = "card_attempt_likely"
    elif origin == "codex_exec" or source == "exec":
        role = "exec_unattributed"
    elif source in ("cli", "vscode") or origin in ("codex_cli_rs", "codex_tui", "codex_vscode"):
        role = "interactive_unverified"
    else:
        role = "unknown"
    return (origin, source, "yes" if worktree else "no", "yes" if prompt else "no", role)


def hint(value, labels):
    label = known(value, labels)
    if label != "other":
        return label
    if not isinstance(value, str):
        value = json.dumps(value, sort_keys=True, ensure_ascii=True, separators=(",", ":"))
    raw = value.encode("utf-8", "surrogatepass")
    return f"sha256:{hashlib.sha256(raw).hexdigest()[:6]}:len{len(raw)}"


def source_hints(meta, wake):
    version = meta.get("cli_version")
    version = (version if isinstance(version, str) and
               re.fullmatch(r"\d{1,4}\.\d{1,4}\.\d{1,4}(?:-(?:alpha|beta|rc)\.\d{1,4})?", version)
               else "missing" if version is None else "other")
    source = meta.get("source")
    if isinstance(source, dict) and set(source) == {"custom"} and source["custom"] in SOURCE_HINTS:
        source_label = "custom:" + source["custom"]
    else:
        source_label = hint(source, SOURCE_HINTS)
    return (hint(meta.get("originator"), ORIGINATOR_HINTS), source_label,
            version, "yes" if meta.get("has_instructions") else "no", "yes" if wake else "no")


def usage_stats(group, threads):
    covered = [v for _, v in group if v is not None]
    n, m = len(group), len(covered)
    h = len({at.replace(minute=0, second=0, microsecond=0) for at, _ in group})
    inp, cache, out = (map(sum, zip(*covered)) if covered else ("NA", "NA", "NA"))
    uncached = inp - cache if m else "NA"
    return (threads, n, m, n - m, f"{100*m/n:.1f}" if n else "NA", inp, cache, uncached, out, h,
            f"{uncached/h:.1f}" if m and h else "NA", f"{uncached/m:.1f}" if m else "NA")


def report_class_usage(groups, hints):
    print("window\tclassification\toriginator\tsource\tturn_bucket\tthreads\tobserved_turns"
          "\tcovered_turns\tmissing_turns\tcoverage_pct\tinput\tcached_input\tuncached_input"
          "\toutput\tactive_utc_hour_buckets\tuncached_per_active_hour\tuncached_per_covered_turn")
    for key, threads in sorted(groups.items()):
        rows = [row for thread in threads for row in thread]
        print(*key, *usage_stats(rows, len(threads)), sep="\t")
    print("window\tclassification\tturn_bucket\toriginator_hint\tsource_hint\tcli_version"
          "\thas_instructions\tfirst_user_wake_marker\tfiles")
    for key, n in sorted(hints.items()):
        print(*key, n, sep="\t")


def main():
    ap = argparse.ArgumentParser(add_help=False)
    ap.add_argument("--codex-home", default=os.environ.get("CODEX_HOME") or "~/.codex")
    ap.add_argument("--cardex-home", default=os.environ.get("CARDEX_HOME") or "~/.cardex")
    ap.add_argument("--sessions-dir")
    modes = ap.add_mutually_exclusive_group()
    modes.add_argument("--classify-only", action="store_true")
    modes.add_argument("--usage-by-class", action="store_true")
    ap.add_argument("--manager-thread", action="append", default=[])
    ap.add_argument("--worktree-root", action="append", default=[])
    ap.add_argument("--start", default="2026-12-03T00:00:00Z")
    ap.add_argument("--split", default="2026-12-10T00:00:00Z")
    ap.add_argument("--end", default="2026-12-17T00:00:00Z")
    ap.add_argument("rollouts", nargs="*")
    args = ap.parse_args()
    a, b, c = map(timestamp, (args.start, args.split, args.end))
    if a is None or b is None or c is None or not a < b < c or any(x.microsecond for x in (a, b, c)):
        raise ValueError
    windows = (("before", a, b), ("after", b, c))
    grouped = args.classify_only or args.usage_by_class
    if (args.sessions_dir and args.rollouts or
            args.usage_by_class and (not args.sessions_dir or args.manager_thread) or
            args.manager_thread and not args.sessions_dir or
            args.sessions_dir and not grouped and not args.manager_thread or
            any(not re.fullmatch(THREAD_ID, t) for t in args.manager_thread)):
        raise ValueError
    selected, matched = set(args.manager_thread), set()
    # Only an explicitly named sessions root can be resolved through a symlink.
    root = (absolute(args.sessions_dir).resolve(strict=True) if args.sessions_dir
            else absolute(args.codex_home) / "sessions")
    worktree_roots = {absolute(args.cardex_home) / s for s in ("worktrees", "attempts")}
    worktree_roots.update(absolute(s) for s in args.worktree_root)
    paths = rollout_paths(root) if args.sessions_dir else args.rollouts
    rows, statuses, ids, counts = [], Counter(), set(), Counter()
    usage_groups, hints = defaultdict(list), Counter()
    for raw in paths:
        try:
            path = absolute(raw)
            rel = path.relative_to(root)
            match = ROLLOUT.fullmatch(rel.name)
            if not match or (rel.parent != Path(".") and not DATE_DIR.fullmatch(rel.parent.as_posix())):
                raise ValueError
            thread = match[1]
            if args.sessions_dir and not grouped and thread not in selected:
                continue
            if thread in ids:
                statuses["duplicate_threads_skipped"] += 1
                continue
            output, diag, meta, prompt = scan(path, measure=not args.classify_only)
            ids.add(thread)
            card, wake = prompt
            features = classify(meta, card, worktree_roots, thread in selected)
            if grouped:
                origin, source, _, _, role = features
                for name, lo, hi in windows:
                    group = [(at, v) for at, _, v in output if at is not None and lo <= at < hi]
                    n = len(group)
                    if n:
                        bucket = "1" if n == 1 else "2-5" if n <= 5 else "6+"
                        if args.classify_only:
                            counts[(name, *features, bucket)] += 1
                        else:
                            usage_groups[(name, role, origin, source, bucket)].append(group)
                            if "other" in (origin, source):
                                hints[(name, role, bucket, *source_hints(meta, wake))] += 1
                statuses["turns_without_time"] += sum(at is None for at, _, _ in output)
            elif features[-1] == "manager_selection_conflict":
                statuses["manager_selection_conflicts"] += 1
            else:
                rows.extend((thread, *row) for row in output)
                if thread in selected:
                    matched.add(thread)
            statuses.update(diag)
            statuses["files_read"] += 1
        except (OSError, ValueError):
            statuses["rejected_or_unreadable_files"] += 1
    if args.classify_only:
        print("window\toriginator\tsource\tcardex_worktree\tcard_prompt\tclassification\tturn_bucket\tfiles")
        for key, n in sorted(counts.items()):
            print(*key, n, sep="\t")
    elif args.usage_by_class:
        report_class_usage(usage_groups, hints)
    else:
        statuses["turns_without_time"] = sum(at is None for _, at, _, _ in rows)
        report_usage(rows, windows)
    print("source\tmetric\tcount")
    for label in ("files_read", "rejected_or_unreadable_files", "duplicate_threads_skipped",
                  "malformed_lines", "turns_without_time"):
        print("codex", label, statuses[label], sep="\t")
    if grouped:
        return
    if selected:
        print("codex", "manager_threads_requested", len(selected), sep="\t")
        print("codex", "manager_threads_included", len(matched), sep="\t")
        print("codex", "manager_selection_conflicts", statuses["manager_selection_conflicts"], sep="\t")
    report_cardex(args.cardex_home, windows)


def report_usage(rows, windows):
    print("window\tcohort\tthreads\tobserved_turns\tcovered_turns\tmissing_turns\tcoverage_pct"
          "\tinput\tcached_input\tuncached_input\toutput\tactive_utc_hour_buckets"
          "\tinput_per_active_hour\tcached_per_active_hour\tuncached_per_active_hour\toutput_per_active_hour")
    for name, lo, hi in windows:
        for cohort in (*KINDS, "all"):
            group = [(thread, at, v) for thread, at, kind, v in rows
                     if at is not None and lo <= at < hi and cohort in (kind, "all")]
            covered = [v for _, _, v in group if v is not None]
            n, m = len(group), len(covered)
            h = len({at.replace(minute=0, second=0, microsecond=0) for _, at, _ in group})
            inp, cache, out = (map(sum, zip(*covered)) if covered else ("NA", "NA", "NA"))
            uncached = inp - cache if m else "NA"
            print(name, cohort, len({t for t, _, _ in group}), n, m, n - m,
                  f"{100*m/n:.1f}" if n else "NA", inp, cache, uncached, out, h,
                  f"{inp/h:.1f}" if m and h else "NA",
                  f"{cache/h:.1f}" if m and h else "NA",
                  f"{uncached/h:.1f}" if m and h else "NA",
                  f"{out/h:.1f}" if m and h else "NA", sep="\t")


def report_cardex(home, windows):
    print("agy\tno_verified_usage_source\tNA")
    print("window\tmetric\tutc_hour\ttype\tcount")
    try:
        reports = sqlite_report(absolute(home) / "cardex.db", windows)
        for name, label, values in reports:
            if not values:
                print(name, label, "-", "-", "0" if values == [] else "NA", sep="\t")
            for row in values or ():
                if len(row) == 2:
                    print(name, label, "-", *row, sep="\t")
                else:
                    print(name, label, *row, sep="\t")
    except (OSError, ValueError, sqlite3.Error):
        print("all\tcardex_snapshot_missing_busy_or_unsupported\t-\t-\tNA")


try:
    main()
except (ValueError, OSError, OverflowError, SystemExit):
    print("source\tmetric\tcount\nprobe\tinvalid_arguments_or_environment\tNA")
    sys.exit(2)
PY
