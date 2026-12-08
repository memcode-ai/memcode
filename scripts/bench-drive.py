#!/usr/bin/env python3
"""bench-drive.py — drive one multi-turn memcode session headlessly over the
stream-json protocol and report its per-request usage (usage.jsonl).

  scripts/bench-drive.py --bin <memcode> --cwd <worktree> --pin sonnet \
      --turn "first message" --turn "second message" ...

Prints one JSON object: session id, per-turn wall time and outcome, and the
per-request usage records (counts only). Used by the efficiency audit's live
A/B runs; costs real provider usage.
"""
import argparse, json, os, subprocess, sys, time, glob


def send(p, typ, data, id=None):
    env = {"version": "1", "type": typ, "data": data}
    if id:
        env["id"] = id
    p.stdin.write(json.dumps(env) + "\n")
    p.stdin.flush()


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--bin", required=True)
    ap.add_argument("--cwd", required=True)
    ap.add_argument("--pin", required=True)
    ap.add_argument("--mode", default="auto")
    ap.add_argument("--turn", action="append", required=True)
    ap.add_argument("--timeout", type=int, default=900)
    a = ap.parse_args()
    p = subprocess.Popen([a.bin, "run", "--protocol", "stream-json"], cwd=a.cwd, stdin=subprocess.PIPE,
                         stdout=subprocess.PIPE, stderr=subprocess.DEVNULL, text=True, bufsize=1)
    send(p, "initialize", {"cwd": a.cwd, "mode": a.mode, "pin": a.pin})
    sid, turns = None, []

    def read_until(kinds, deadline):
        while time.time() < deadline:
            line = p.stdout.readline()
            if not line:
                return None
            try:
                ev = json.loads(line)
            except ValueError:
                continue
            if ev.get("type") == "initialized":
                nonlocal sid
                sid = (ev.get("data") or {}).get("session_id")
            if ev.get("type") == "permission_request":
                send(p, "permission_response", {"allow": True}, ev.get("id"))
            if ev.get("type") == "ask_request":
                send(p, "ask_response", {"answer": "proceed with your recommendation"}, ev.get("id"))
            if ev.get("type") in kinds:
                return ev
        return None

    read_until({"initialized"}, time.time() + 60)
    for t in a.turn:
        t0 = time.time()
        send(p, "user_turn", {"text": t})
        ev = read_until({"result", "error"}, time.time() + a.timeout)
        turns.append({"text": t[:60], "wall_s": round(time.time() - t0, 1),
                      "outcome": ev.get("type") if ev else "timeout",
                      "data": (ev or {}).get("data")})
    try:
        p.stdin.close()
        p.wait(timeout=60)
    except Exception:
        p.kill()
    # The session id is assigned on the first turn; find the trail by the
    # worktree's state directory (one session per fresh worktree).
    key = os.path.realpath(a.cwd).replace("/", "-")
    recs = []
    files = sorted(glob.glob(os.path.expanduser(f"~/.memcode/projects/{key}/sessions/*/usage.jsonl")), key=os.path.getmtime)
    if files:
        sid = sid or os.path.basename(os.path.dirname(files[-1]))
        with open(files[-1]) as fh:
            recs = [json.loads(l) for l in fh if l.strip()]
    print(json.dumps({"session": sid, "turns": turns, "usage": recs}))


if __name__ == "__main__":
    main()
