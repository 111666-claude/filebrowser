#!/usr/bin/env python3
"""Black-box acceptance verifier for the bounded operation audit log.

This script builds the File Browser binary from the repository root, boots it
against a temporary database and root directory, provisions an admin and two
ordinary users through the HTTP API, and replays an interleaved two-user
scenario:

  alice move file -> bob move file
  alice recursive delete (4 nodes) -> bob recursive delete (4 nodes)
  alice/bob create shares
  alice forbidden cross-user share revoke (must be 403, no audit entry)
  alice revoke her share -> bob revoke his share
  alice recursive move (4 nodes)
  alice/bob create password shares and revoke them

It then queries GET /api/audit and checks the exact insertion order, operator,
normalized paths, actions, results, request ids, affected counts, user/time/
action filters, paging, the success-only guarantee (failed attempts absent),
the absence of secrets in audit JSON, and the rule that ordinary users can
only read their own records.

Exit code 0 means every check passed. It prints a single
"AUDIT_VERIFY_OK ..." marker on success and "AUDIT_VERIFY_FAIL ..." on failure.
Only the script's own concise progress lines go to stdout; the server log is
written to a file and only dumped on failure.
"""

from __future__ import annotations

import json
import os
import re
import shutil
import socket
import subprocess
import sys
import tempfile
import time
import urllib.error
import urllib.parse
import urllib.request
from datetime import datetime, timezone
from pathlib import Path

REPO = Path(__file__).resolve().parent.parent
MARK_OK = "AUDIT_VERIFY_OK"
MARK_FAIL = "AUDIT_VERIFY_FAIL"


class VerifyError(Exception):
    pass


class Http:
    def __init__(self, base: str):
        self.base = base.rstrip("/")

    def request(self, method: str, path: str, body=None, token: str | None = None,
                req_id: str | None = None) -> tuple[int, str, dict[str, str]]:
        data = None
        headers = {}
        if body is not None:
            if isinstance(body, (dict, list)):
                data = json.dumps(body).encode("utf-8")
                headers["Content-Type"] = "application/json"
            elif isinstance(body, str):
                data = body.encode("utf-8")
                headers["Content-Type"] = "application/json"
            else:
                data = body
        if token:
            headers["X-Auth"] = token
        if req_id:
            headers["X-Request-ID"] = req_id
        req = urllib.request.Request(self.base + path, data=data, headers=headers, method=method)
        try:
            with urllib.request.urlopen(req, timeout=30) as resp:
                # Go canonicalizes header names (X-Request-ID -> X-Request-Id);
                # normalize to lowercase for case-insensitive lookup.
                hdrs = {k.lower(): v for k, v in resp.headers.items()}
                return resp.status, resp.read().decode("utf-8", "replace"), hdrs
        except urllib.error.HTTPError as exc:
            hdrs = {k.lower(): v for k, v in exc.headers.items()}
            return exc.code, exc.read().decode("utf-8", "replace"), hdrs


def free_port() -> int:
    sock = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
    try:
        sock.bind(("127.0.0.1", 0))
        return sock.getsockname()[1]
    finally:
        sock.close()


def build_binary(work: Path) -> Path:
    binary = Path(os.environ.get("FB_AUDIT_BIN", "")) if os.environ.get("FB_AUDIT_BIN") else work / "filebrowser"
    if binary.exists() and os.environ.get("FB_AUDIT_BIN"):
        return binary
    go = shutil.which("go")
    if not go:
        raise VerifyError("go toolchain not found on PATH; set FB_AUDIT_BIN to a built binary")
    proc = subprocess.run([go, "build", "-o", str(binary), "."], cwd=REPO,
                         capture_output=True, text=True, timeout=420)
    if proc.returncode != 0:
        raise VerifyError(f"go build failed:\n{proc.stderr[-2000:]}")
    return binary


def seed_tree(root: Path) -> None:
    dirs = [
        root / "alice" / "proj" / "sub",
        root / "alice" / "deltree" / "sub",
        root / "bob" / "bdeltree" / "sub",
    ]
    for d in dirs:
        d.mkdir(parents=True, exist_ok=True)

    files = {
        "alice/a-move.txt": "alice move me",
        "alice/proj/p1.txt": "p1",
        "alice/proj/sub/p2.txt": "p2",
        "alice/deltree/d1.txt": "d1",
        "alice/deltree/sub/d2.txt": "d2",
        "alice/shareme.txt": "share-me",
        "alice/pwshare.txt": "pw-share",
        "bob/b-move.txt": "bob move me",
        "bob/bdeltree/d1.txt": "d1",
        "bob/bdeltree/sub/d2.txt": "d2",
        "bob/bshare.txt": "b-share",
        "bob/b-pwshare.txt": "bob-pw-share",
    }
    for rel, content in files.items():
        p = root / rel
        p.parent.mkdir(parents=True, exist_ok=True)
        p.write_text(content, encoding="utf-8")


def wait_for_server(http: Http, log_path: Path, proc: subprocess.Popen, deadline_s: float = 90.0) -> str:
    deadline = time.time() + deadline_s
    password = ""
    while time.time() < deadline:
        if proc.poll() is not None:
            tail = log_path.read_text(errors="replace")[-3000:] if log_path.exists() else ""
            raise VerifyError(f"server process exited early (code {proc.returncode}). log tail:\n{tail}")
        if log_path.exists():
            log = log_path.read_text(errors="replace")
            m = re.search(r"randomly generated password:\s*(\S+)", log)
            if m:
                password = m.group(1)
            if "Listening on" in log and password:
                try:
                    status, _, _ = http.request("GET", "/health")
                    if status == 200:
                        return password
                except Exception:
                    pass
        time.sleep(0.25)
    raise VerifyError("timed out waiting for server readiness")


def qs(params: dict) -> str:
    return urllib.parse.urlencode(params)


def main() -> int:
    keep = os.environ.get("FB_AUDIT_VERIFY_KEEP") == "1"
    work = Path(tempfile.mkdtemp(prefix="fb-audit-verify-"))
    server_proc: subprocess.Popen | None = None
    log_path = work / "server.log"
    try:
        root = work / "root"
        root.mkdir()
        db = work / "filebrowser.db"
        port = free_port()
        base = f"http://127.0.0.1:{port}"
        http = Http(base)

        print(f"[setup] workdir={work} port={port}")
        binary = build_binary(work)
        seed_tree(root)

        log_f = open(log_path, "wb")
        server_proc = subprocess.Popen(
            [str(binary), "-d", str(db), "-r", str(root), "-a", "127.0.0.1",
             "-p", str(port), "--disableExec"],
            cwd=str(REPO), stdout=log_f, stderr=subprocess.STDOUT,
            stdin=subprocess.DEVNULL,
        )
        admin_pwd = wait_for_server(http, log_path, server_proc)
        print("[setup] server ready; quick-setup admin password captured")

        # ---- bootstrap admin and two users ----
        status, body, _ = http.request("POST", "/api/login",
                                       {"username": "admin", "password": admin_pwd})
        if status != 200 or not body.strip():
            raise VerifyError(f"admin login failed status={status} body={body[:300]}")
        admin_tok = body.strip()

        def create_user(name: str, password: str, scope: str) -> None:
            payload = {
                "what": "user",
                "current_password": admin_pwd,
                "data": {
                    "username": name,
                    "password": password,
                    "scope": scope,
                    "perm": {"admin": False, "execute": False, "create": True,
                             "modify": True, "rename": True, "delete": True,
                             "share": True, "download": True},
                },
            }
            st, resp, _ = http.request("POST", "/api/users", payload, token=admin_tok)
            if st not in (200, 201):
                raise VerifyError(f"create user {name} failed status={st} body={resp[:300]}")

        create_user("alice", "AlicePass-12345!", "/alice")
        create_user("bob", "BobPass-12345!!", "/bob")

        def login(name: str, password: str) -> str:
            st, resp, _ = http.request("POST", "/api/login", {"username": name, "password": password})
            if st != 200 or not resp.strip():
                raise VerifyError(f"login {name} failed status={st} body={resp[:300]}")
            return resp.strip()

        alice_tok = login("alice", "AlicePass-12345!")
        bob_tok = login("bob", "BobPass-12345!!")

        st, body, _ = http.request("GET", "/api/users", token=admin_tok)
        if st != 200:
            raise VerifyError(f"list users failed status={st}")
        users = {u["username"]: u["id"] for u in json.loads(body)}
        alice_id, bob_id = users["alice"], users["bob"]
        print(f"[setup] users ready: alice id={alice_id}, bob id={bob_id}")

        # ---- interleaved scenario; expected audit stream in order ----
        expected: list[dict] = []

        def check_status(st: int, want: int, label: str) -> None:
            if st != want:
                raise VerifyError(f"{label}: expected HTTP {want}, got {st}")
            print(f"[ok] {label} -> {st}")

        def patch_move(tok: str, src: str, dst: str, rid: str, user: str, affected: int) -> None:
            path = f"/api/resources{src}?" + qs({"action": "rename", "destination": dst})
            st, _, headers = http.request("PATCH", path, token=tok, req_id=rid)
            check_status(st, 200, f"{user} move {src} -> {dst} ({rid})")
            if headers.get("x-request-id") != rid:
                raise VerifyError(f"request-id echo mismatch: {headers.get('x-request-id')!r}")
            expected.append({"requestID": rid, "username": user, "action": "move",
                             "path": src, "destination": dst, "affected": affected})

        def delete_path(tok: str, path: str, rid: str, user: str, affected: int) -> None:
            st, _, _ = http.request("DELETE", f"/api/resources{path}", token=tok, req_id=rid)
            check_status(st, 204, f"{user} delete {path} ({rid})")
            expected.append({"requestID": rid, "username": user, "action": "delete",
                             "path": path, "destination": "", "affected": affected})

        def create_share(tok: str, path: str, password: str = "") -> str:
            payload = {"password": password, "expires": "2", "unit": "hours"} if password else {}
            st, body, _ = http.request("POST", f"/api/share{path}", payload, token=tok)
            check_status(st, 200, f"create share {path}")
            link = json.loads(body)
            if not link.get("hash"):
                raise VerifyError(f"share response missing hash: {body[:200]}")
            return link["hash"]

        def revoke_share(tok: str, hash_: str, rid: str, user: str, path: str) -> None:
            st, _, _ = http.request("DELETE", f"/api/share/{hash_}", token=tok, req_id=rid)
            check_status(st, 204, f"{user} revoke share {path} ({rid})")
            expected.append({"requestID": rid, "username": user, "action": "share_revoke",
                             "path": path, "destination": "", "affected": 1})

        patch_move(alice_tok, "/a-move.txt", "/a-moved.txt", "py-rid-01", "alice", 1)
        patch_move(bob_tok, "/b-move.txt", "/b-moved.txt", "py-rid-02", "bob", 1)
        delete_path(alice_tok, "/deltree", "py-rid-03", "alice", 4)
        delete_path(bob_tok, "/bdeltree", "py-rid-04", "bob", 4)

        share_a1 = create_share(alice_tok, "/shareme.txt")
        share_b1 = create_share(bob_tok, "/bshare.txt")

        # Failed cross-user revocation: 403 and must not create an audit row.
        st, _, _ = http.request("DELETE", f"/api/share/{share_b1}", token=alice_tok,
                                 req_id="py-rid-neg-1")
        check_status(st, 403, "alice forbidden to revoke bob share")

        revoke_share(alice_tok, share_a1, "py-rid-07", "alice", "/shareme.txt")
        revoke_share(bob_tok, share_b1, "py-rid-08", "bob", "/bshare.txt")

        patch_move(alice_tok, "/proj", "/proj-moved", "py-rid-09", "alice", 4)

        share_a2 = create_share(alice_tok, "/pwshare.txt", "AliceSecret-9f3k2q")
        share_b2 = create_share(bob_tok, "/b-pwshare.txt", "BobSecret-7q2z8x")
        revoke_share(alice_tok, share_a2, "py-rid-12", "alice", "/pwshare.txt")
        revoke_share(bob_tok, share_b2, "py-rid-13", "bob", "/b-pwshare.txt")

        # Other failed attempts must stay out of the success log.
        st, _, _ = http.request("DELETE", "/api/resources/does-not-exist.txt", token=alice_tok,
                                req_id="py-rid-neg-2")
        check_status(st, 404, "delete missing file rejected")
        st, _, _ = http.request("DELETE", "/api/resources/", token=alice_tok, req_id="py-rid-neg-3")
        check_status(st, 403, "delete scope root rejected")
        st, _, _ = http.request("GET", "/api/audit?order=asc")
        check_status(st, 401, "audit without token rejected")

        # Filesystem side effects match the recorded results.
        for rel, exists in [
            ("alice/a-moved.txt", True), ("alice/a-move.txt", False),
            ("alice/deltree", False), ("bob/bdeltree", False),
            ("alice/proj-moved/p1.txt", True), ("alice/proj-moved/sub/p2.txt", True),
            ("alice/proj", False), ("bob/b-moved.txt", True),
        ]:
            if (root / rel).exists() != exists:
                raise VerifyError(f"filesystem state mismatch for {rel}: exists={(root / rel).exists()} want={exists}")
        print("[ok] filesystem outcomes match move/delete operations")

        # ---- admin audit stream: exact order and fields ----
        st, body, _ = http.request("GET", "/api/audit?" + qs({"order": "asc", "limit": "100"}),
                                   token=admin_tok)
        check_status(st, 200, "admin query audit stream")
        audit = json.loads(body)
        items = audit["items"]
        if audit["total"] != len(expected) or len(items) != len(expected):
            raise VerifyError(f"audit total={audit['total']} items={len(items)}, want {len(expected)}")
        for i, want in enumerate(expected):
            e = items[i]
            for key in ("requestID", "username", "action", "path", "destination", "affected"):
                # destination carries omitempty, so absent JSON decodes to None.
                got = e.get(key)
                if key == "destination" and got is None:
                    got = ""
                if got != want[key]:
                    raise VerifyError(
                        f"entry {i} ({want['requestID']}) field {key}: got {got!r}, want {want[key]!r}; "
                        f"full entry={json.dumps(e)}")
            if e.get("result") != "success" or e.get("id") != i + 1 or not e.get("time"):
                raise VerifyError(f"entry {i} bad result/id/time: {json.dumps(e)}")
        print(f"[ok] {len(expected)} audit entries match expected interleaved order and fields")

        # Secrets must not appear anywhere in the audit response.
        lowered = body.lower()
        for secret in ("AliceSecret-9f3k2q", "BobSecret-7q2z8x", admin_tok, alice_tok, bob_tok):
            if secret in body:
                raise VerifyError("audit response contains a sensitive value")
        if '"password"' in lowered or '"token"' in lowered:
            raise VerifyError("audit response exposes a password/token field")
        print("[ok] audit JSON contains no passwords, tokens or JWTs")

        def audit_query(tok: str, params: dict) -> dict:
            st, resp, _ = http.request("GET", "/api/audit?" + qs(params), token=tok)
            if st != 200:
                raise VerifyError(f"audit query {params} failed status={st}: {resp[:200]}")
            return json.loads(resp)

        resp = audit_query(admin_tok, {"userID": alice_id, "order": "asc"})
        if resp["total"] != 5 or any(e["userID"] != alice_id for e in resp["items"]):
            raise VerifyError(f"admin filter userID=alice wrong: total={resp['total']}")
        resp = audit_query(admin_tok, {"username": "bob", "order": "asc"})
        if resp["total"] != 4:
            raise VerifyError(f"admin filter username=bob total={resp['total']}, want 4")
        resp = audit_query(admin_tok, {"action": "delete", "order": "asc"})
        if resp["total"] != 2 or [e["path"] for e in resp["items"]] != ["/deltree", "/bdeltree"]:
            raise VerifyError(f"action=delete filter wrong: {json.dumps(resp['items'])}")
        resp = audit_query(admin_tok, {"action": "share_revoke", "order": "asc"})
        if resp["total"] != 4:
            raise VerifyError(f"action=share_revoke total={resp['total']}, want 4")
        resp = audit_query(admin_tok, {"action": "rename", "order": "asc"})
        if resp["total"] != 3:
            raise VerifyError(f"action=rename alias total={resp['total']}, want 3")
        print("[ok] admin filters by user, username and action (incl. aliases)")

        now = datetime.now(timezone.utc)
        hour_ago = now.timestamp() - 3600
        hour_ahead = now.timestamp() + 3600
        resp = audit_query(admin_tok, {"start": datetime.fromtimestamp(hour_ago, timezone.utc).isoformat(),
                                      "end": datetime.fromtimestamp(hour_ahead, timezone.utc).isoformat(),
                                      "order": "asc"})
        if resp["total"] != len(expected):
            raise VerifyError(f"RFC3339 time window total={resp['total']}, want {len(expected)}")
        resp = audit_query(admin_tok, {"start": str(int(hour_ahead))})
        if resp["total"] != 0:
            raise VerifyError(f"future start total={resp['total']}, want 0")
        resp = audit_query(admin_tok, {"end": str(int(hour_ago))})
        if resp["total"] != 0:
            raise VerifyError(f"past end total={resp['total']}, want 0")
        print("[ok] time-range filters (RFC3339 and unix)")

        page = audit_query(admin_tok, {"limit": "3"})  # default desc
        if [e["id"] for e in page["items"]] != [9, 8, 7] or page["total"] != 9:
            raise VerifyError(f"default desc page wrong: {[e['id'] for e in page['items']]}")
        page = audit_query(admin_tok, {"limit": "3", "offset": "3", "order": "asc"})
        if [e["id"] for e in page["items"]] != [4, 5, 6]:
            raise VerifyError(f"offset page wrong: {[e['id'] for e in page['items']]}")
        page = audit_query(admin_tok, {"limit": "999999", "order": "asc"})
        if page["limit"] != 1000 or len(page["items"]) != 9:
            raise VerifyError(f"limit clamp wrong: limit={page['limit']} len={len(page['items'])}")
        print("[ok] bounded paging and newest-first default ordering")

        # ---- ordinary users are scoped to their own records ----
        alice_view = audit_query(alice_tok, {"order": "asc", "limit": "100"})
        if alice_view["total"] != 5 or any(e["userID"] != alice_id for e in alice_view["items"]):
            raise VerifyError("alice could read records outside her own scope")
        probe = audit_query(alice_tok, {"userID": bob_id, "order": "asc"})
        if probe["total"] != 5 or any(e["userID"] != alice_id for e in probe["items"]):
            raise VerifyError("alice userID=bob probe was not forced to self-scope")
        probe_name = audit_query(alice_tok, {"username": "bob", "order": "asc"})
        if probe_name["total"] != 5:
            raise VerifyError("alice username=bob probe was not forced to self-scope")
        bob_view = audit_query(bob_tok, {"order": "asc", "limit": "100"})
        if bob_view["total"] != 4 or any(e["userID"] != bob_id for e in bob_view["items"]):
            raise VerifyError("bob could read records outside his own scope")
        print("[ok] ordinary users see only their own audit records; user filters are ignored")

        print(f"{MARK_OK}: 9 entries, two users interleaved, order/results/counts/filters/permissions verified")
        return 0

    except Exception as exc:  # noqa: BLE001 - top-level verifier report
        print(f"{MARK_FAIL}: {exc}")
        if log_path.exists():
            tail = log_path.read_text(errors="replace")[-4000:]
            print("----- server log tail -----")
            print(tail)
        print(f"[debug] workdir retained at {work}")
        return 1
    finally:
        if server_proc is not None:
            server_proc.terminate()
            try:
                server_proc.wait(timeout=5)
            except subprocess.TimeoutExpired:
                server_proc.kill()
                server_proc.wait(timeout=5)
        if not keep and work.exists():
            shutil.rmtree(work, ignore_errors=True)


if __name__ == "__main__":
    sys.exit(main())
