#!/usr/bin/env python3
"""End-to-end verification for user-initiated asynchronous archive tasks.

Drives a real `filebrowser` server binary over HTTP and checks the acceptance
scenarios from the task brief:

  1. fixed three files  -> task status/progress + downloaded ZIP contents
  2. dropped connection -> partial read then full re-download + Range resume
  3. duplicate tasks    -> identical creates collapse to one task/artifact
  4. delete one item   -> task fails explicitly naming the missing entry,
                          no ZIP is claimable
  5. cancel + retry    -> same task id, exactly one final ZIP
  6. restart            -> completed archive survives process restart
  7. permission loss   -> revoked Download blocks the old archive claim

Only the Python standard library is used. Run in isolated mode:

    python3 -I scripts/verify_async_archives.py
    python3 -I scripts/verify_async_archives.py --binary /path/to/filebrowser
"""

from __future__ import annotations

import argparse
import hashlib
import io
import json
import os
import random
import signal
import socket
import subprocess
import sys
import tempfile
import time
import urllib.error
import urllib.request
import zipfile
from pathlib import Path

REPO_ROOT = Path(__file__).resolve().parent.parent

# Bypass any ambient HTTP(S) proxy for localhost traffic.
OPENER = urllib.request.build_opener(urllib.request.ProxyHandler({}))

RESULTS: list[tuple[str, bool, str]] = []


def check(name: str, ok: bool, detail: str = "") -> bool:
    RESULTS.append((name, bool(ok), detail))
    mark = "PASS" if ok else "FAIL"
    print(f"[{mark}] {name}" + (f" -- {detail}" if detail else ""), flush=True)
    return ok


def http_request(method: str, url: str, token: str | None = None,
                 body=None, headers: dict | None = None, timeout: int = 60):
    data = None
    hdrs = {"Accept": "application/json"}
    if token:
        hdrs["X-Auth"] = token
    if body is not None:
        data = json.dumps(body).encode("utf-8")
        hdrs["Content-Type"] = "application/json"
    if headers:
        hdrs.update(headers)
    req = urllib.request.Request(url, data=data, headers=hdrs, method=method)
    try:
        with OPENER.open(req, timeout=timeout) as resp:
            return resp.status, dict(resp.headers), resp.read()
    except urllib.error.HTTPError as exc:
        return exc.code, dict(exc.headers), exc.read()


def json_call(method, base, path, token, body=None, timeout=60):
    status, _hdrs, raw = http_request(method, base + path, token, body=body, timeout=timeout)
    try:
        parsed = json.loads(raw.decode("utf-8")) if raw else None
    except json.JSONDecodeError:
        parsed = None
    return status, parsed, raw


def wait_status(base, token, tid, want=None, terminal=("failed", "canceled", "expired"),
                timeout=60.0, interval=0.02):
    deadline = time.time() + timeout
    last = None
    while time.time() < deadline:
        status, view, _ = json_call("GET", base, f"/api/archives/{tid}", token)
        if status != 200:
            raise RuntimeError(f"poll {tid} failed: HTTP {status}")
        last = view
        if want is not None and view.get("status") == want:
            return view
        if view.get("status") in terminal:
            return view
        time.sleep(interval)
    raise AssertionError(f"timed out waiting for {want or terminal}; last={last}")


def wait_running(base, token, tid, timeout=20.0):
    """Wait until the worker has started (status=running)."""
    deadline = time.time() + timeout
    last = None
    while time.time() < deadline:
        status, view, _ = json_call("GET", base, f"/api/archives/{tid}", token)
        if status != 200:
            raise RuntimeError(f"poll {tid} failed: HTTP {status}")
        last = view
        if view.get("status") == "running":
            return view
        if view.get("status") in ("failed", "canceled", "succeeded", "expired"):
            return view
        time.sleep(0.01)
    raise AssertionError(f"task never reached running; last={last}")


def validate_zip(raw: bytes, expected: dict[str, bytes], label: str) -> bool:
    try:
        zf = zipfile.ZipFile(io.BytesIO(raw))
    except zipfile.BadZipFile as exc:
        return check(label, False, f"not a ZIP: {exc}")
    bad = zf.testzip()
    if bad is not None:
        return check(label, False, f"corrupt entry {bad}")
    files = {n for n in zf.namelist() if not n.endswith("/")}
    ok = True
    if set(files) != set(expected):
        check(label, False, f"entries {sorted(files)} != expected {sorted(expected)}")
        ok = False
    for name, content in expected.items():
        if name in files:
            actual = zf.read(name)
            if actual != content:
                check(label, False, f"content mismatch for {name}")
                ok = False
    return check(label, ok, f"{len(files)} entries verified")


def free_port() -> int:
    s = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
    s.bind(("127.0.0.1", 0))
    port = s.getsockname()[1]
    s.close()
    return port


class Server:
    def __init__(self, binary: Path, ws: Path, port: int):
        self.binary = binary
        self.ws = ws
        self.root = ws / "root"
        self.state = ws / "state"
        self.state.mkdir(parents=True, exist_ok=True)
        self.port = port
        self.proc = None
        self.stdout = open(ws / "stdout.log", "wb")
        self.logfile = open(ws / "server.log", "wb")

    def start(self):
        args = [
            str(self.binary), "--noauth", "--username", "admin",
            "--address", "127.0.0.1", "--port", str(self.port),
            "--root", str(self.root),
            "--database", str(self.state / "fb.db"),
            "--log", str(self.ws / "server.log"),
        ]
        self.proc = subprocess.Popen(args, stdout=self.stdout, stderr=subprocess.STDOUT)
        deadline = time.time() + 40
        while time.time() < deadline:
            if self.proc.poll() is not None:
                raise RuntimeError(f"server exited early ({self.proc.returncode}); see {self.ws/'stdout.log'}")
            try:
                with OPENER.open(f"http://127.0.0.1:{self.port}/health", timeout=2) as r:
                    if r.status == 200:
                        return
            except Exception:
                time.sleep(0.2)
        raise RuntimeError("server did not become healthy")

    def base(self) -> str:
        return f"http://127.0.0.1:{self.port}"

    def login(self) -> str:
        status, _h, raw = http_request("POST", self.base() + "/api/login", body={})
        if status != 200:
            raise RuntimeError(f"login failed: HTTP {status} {raw[:200]!r}")
        return raw.decode().strip()

    def stop(self):
        if self.proc and self.proc.poll() is None:
            self.proc.send_signal(signal.SIGTERM)
            try:
                self.proc.wait(timeout=15)
            except subprocess.TimeoutExpired:
                self.proc.kill()
                self.proc.wait()
        for f in (self.stdout, self.logfile):
            try:
                f.close()
            except Exception:
                pass

    def archive_dir(self) -> Path:
        return self.state / "archive-jobs"


def build_binary(ws: Path) -> Path:
    binary = ws / "filebrowser"
    print("Building filebrowser binary ...", flush=True)
    proc = subprocess.run(
        ["go", "build", "-o", str(binary), "."],
        cwd=str(REPO_ROOT), capture_output=True, text=True, timeout=600,
    )
    if proc.returncode != 0:
        print(proc.stdout)
        print(proc.stderr, file=sys.stderr)
        raise RuntimeError("go build failed")
    return binary


def make_fixtures(root: Path):
    bundle = root / "bundle"
    bundle.mkdir(parents=True)
    fixed = {
        "a.txt": b"alpha-content\n",
        "b.txt": b"beta-content-longer\n",
        "c.txt": b"gamma\n",
    }
    for name, data in fixed.items():
        (bundle / name).write_bytes(data)

    dup = root / "dup"
    dup.mkdir()
    dup_expected = {f"d{i}.txt": f"dup-{i}\n".encode() for i in range(1, 4)}
    for name, data in dup_expected.items():
        (dup / name).write_bytes(data)

    # Delete scenario: a large incompressible first entry keeps the worker
    # busy while the script removes a later frozen entry. Sorted order makes
    # 00_big.bin entry #0 and b_victim.txt entry #1.
    dele = root / "del"
    dele.mkdir()
    big1 = bytes(random.Random(492).randbytes(48 * 1024 * 1024))
    (dele / "00_big.bin").write_bytes(big1)
    (dele / "b_victim.txt").write_bytes(b"victim-will-be-deleted\n")
    (dele / "c_after.txt").write_bytes(b"after\n")

    # Cancel/retry scenario with a smaller big first entry.
    canc = root / "cancel"
    canc.mkdir()
    big2 = bytes(random.Random(942).randbytes(8 * 1024 * 1024))
    (canc / "00_big.bin").write_bytes(big2)
    cancel_expected = {
        "a.txt": b"cancel-a\n", "b.txt": b"cancel-b\n", "c.txt": b"cancel-c\n",
        "00_big.bin": big2,
    }
    for name, data in cancel_expected.items():
        (canc / name).write_bytes(data)

    rest = root / "restart"
    rest.mkdir()
    restart_expected = {f"r{i}.txt": f"restart-{i}\n".encode() for i in range(1, 4)}
    for name, data in restart_expected.items():
        (rest / name).write_bytes(data)

    perm = root / "perm"
    perm.mkdir()
    (perm / "secret.txt").write_bytes(b"old-archive-secret\n")

    return fixed, dup_expected, cancel_expected, restart_expected


def raw_partial_download(port: int, tid: str, token: str) -> int:
    sock = socket.create_connection(("127.0.0.1", port), timeout=15)
    req = (
        f"GET /api/archives/{tid}/download HTTP/1.1\r\n"
        f"Host: 127.0.0.1:{port}\r\n"
        f"X-Auth: {token}\r\nConnection: close\r\n\r\n"
    )
    sock.sendall(req.encode())
    sock.settimeout(3)
    try:
        chunk = sock.recv(8192)
    except socket.timeout:
        chunk = b""
    sock.close()
    return len(chunk)


def main() -> int:
    parser = argparse.ArgumentParser()
    parser.add_argument("--binary", type=Path, default=None)
    parser.add_argument("--workspace", type=Path, default=None)
    args = parser.parse_args()

    ws = args.workspace or Path(tempfile.mkdtemp(prefix="uid492-archive-verify-"))
    ws.mkdir(parents=True, exist_ok=True)
    print(f"workspace: {ws}")

    binary = args.binary or build_binary(ws)
    if not binary.exists():
        print(f"binary not found: {binary}", file=sys.stderr)
        return 2

    fixed, dup_expected, cancel_expected, restart_expected = make_fixtures(ws / "root")
    port = free_port()
    srv = Server(binary, ws, port)
    srv.start()
    print(f"server: {srv.base()}")
    token = srv.login()
    check("login (noauth) returns token", len(token) > 100, f"{len(token)} chars")
    base = srv.base()
    adir = srv.archive_dir()

    try:
        # ---- Scenario 1: fixed three files -----------------------------
        status, view, _ = json_call("POST", base, "/api/archives", token, {"path": "/bundle"})
        check("S1 create returns 201", status == 201, f"HTTP {status}")
        t1 = view["id"] if view else None
        if view:
            names = sorted(e["name"] for e in view["entries"] if not e["isDir"])
            check("S1 manifest freezes exactly the three files", names == sorted(fixed), str(names))
        done = wait_status(base, token, t1, want="succeeded", timeout=30)
        check("S1 task reports progress 3/3 succeeded",
              done["status"] == "succeeded" and done["processed"] == 3 and done["total"] == 3,
              f"status={done['status']} processed={done['processed']}/{done['total']}")
        dl_status, hdrs, raw = http_request("GET", f"{base}/api/archives/{t1}/download", token)
        check("S1 download HTTP 200 + bundle.zip disposition",
              dl_status == 200 and "bundle.zip" in hdrs.get("Content-Disposition", ""),
              f"HTTP {dl_status} CD={hdrs.get('Content-Disposition')}")
        validate_zip(raw, fixed, "S1 ZIP contains the fixed three files with exact contents")
        check("S1 exactly one artifact file on disk",
              (adir / f"{t1}.zip").exists() and len(list(adir.glob("*.zip"))) == 1,
              str([p.name for p in adir.glob("*")]))

        # ---- Scenario 2: disconnect / re-download / Range ---------------
        n = raw_partial_download(port, t1, token)
        check("S2 partial read before disconnect received bytes", n > 0, f"{n} bytes")
        dl_status, _h, raw2 = http_request("GET", f"{base}/api/archives/{t1}/download", token)
        check("S2 re-download after disconnect HTTP 200", dl_status == 200, f"HTTP {dl_status}")
        validate_zip(raw2, fixed, "S2 re-fetched ZIP is complete and valid")
        rs, rh, rb = http_request("GET", f"{base}/api/archives/{t1}/download", token,
                                  headers={"Range": "bytes=0-99"})
        check("S2 Range request returns 206 with 100 bytes",
              rs == 206 and len(rb) == 100 and rh.get("Content-Range", "").startswith("bytes 0-99/"),
              f"HTTP {rs} len={len(rb)} CR={rh.get('Content-Range')}")

        # ---- Scenario 4 (ordering): duplicate tasks ---------------------
        st_a, va, _ = json_call("POST", base, "/api/archives", token, {"path": "/dup"})
        id_dup = va["id"] if va else None
        st_b, vb, _ = json_call("POST", base, "/api/archives", token, {"path": "/dup"})
        check("S4 duplicate create: first 201, second 200 dedup",
              st_a == 201 and st_b == 200, f"codes={st_a},{st_b}")
        check("S4 duplicate requests return the SAME task id",
              va and vb and va["id"] == vb["id"], f"{id_dup} vs {vb and vb.get('id')}")
        wait_status(base, token, id_dup, want="succeeded", timeout=30)
        _s, _h, zraw = http_request("GET", f"{base}/api/archives/{id_dup}/download", token)
        validate_zip(zraw, dup_expected, "S4 duplicate task ZIP has the three files")
        check("S4 only one artifact for the duplicated task",
              (adir / f"{id_dup}.zip").exists() and not list(adir.glob(f".{id_dup}.tmp")),
              str([p.name for p in adir.glob('*dup*')]))

        # ---- Scenario 3: delete one frozen item ------------------------
        st_d, vd, _ = json_call("POST", base, "/api/archives", token, {"path": "/del"})
        id_del = vd["id"] if vd else None
        check("S3 delete-scenario task created", st_d == 201 and id_del, f"HTTP {st_d}")
        run_view = wait_running(base, token, id_del)
        check("S3 worker started on the frozen manifest", run_view.get("status") == "running",
              run_view.get("status", "?"))
        victim = ws / "root" / "del" / "b_victim.txt"
        victim.unlink()
        check("S3 deleted one frozen item (b_victim.txt)", not victim.exists())
        failed = wait_status(base, token, id_del, timeout=90)
        check("S3 task explicitly FAILED after deletion", failed["status"] == "failed",
              f"status={failed['status']} error={failed.get('error')!r}")
        check("S3 failure names the missing entry", "b_victim.txt" in (failed.get("error") or ""),
              failed.get("error", ""))
        ds, _dh, _db = http_request("GET", f"{base}/api/archives/{id_del}/download", token)
        check("S3 failed task archive is not claimable (409)", ds == 409, f"HTTP {ds}")
        check("S3 no finalized ZIP and no temp file remain",
              not (adir / f"{id_del}.zip").exists() and not (adir / f".{id_del}.tmp").exists(),
              str([p.name for p in adir.glob(f"*{id_del}*")]))

        # ---- Scenario 5: cancel then retry, one result -----------------
        st_c, vc, _ = json_call("POST", base, "/api/archives", token, {"path": "/cancel"})
        id_canc = vc["id"] if vc else None
        wait_running(base, token, id_canc)
        cs, cv, _ = json_call("POST", base, f"/api/archives/{id_canc}/cancel", token)
        check("S5 cancel returns 200", cs == 200, f"HTTP {cs} body={cv}")
        canceled = wait_status(base, token, id_canc, want="canceled", timeout=15)
        check("S5 task reaches canceled", canceled["status"] == "canceled")
        ds2, _dh2, _db2 = http_request("GET", f"{base}/api/archives/{id_canc}/download", token)
        check("S5 canceled archive not claimable (409)", ds2 == 409, f"HTTP {ds2}")
        check("S5 canceled task has no artifact",
              not (adir / f"{id_canc}.zip").exists() and not (adir / f".{id_canc}.tmp").exists())

        rs2, rv, _ = json_call("POST", base, f"/api/archives/{id_canc}/retry", token)
        check("S5 retry returns 200 with the SAME id",
              rs2 == 200 and rv and rv["id"] == id_canc and rv.get("attempt") == 1,
              f"HTTP {rs2} id={rv and rv.get('id')} attempt={rv and rv.get('attempt')}")
        retried = wait_status(base, token, id_canc, want="succeeded", timeout=90)
        check("S5 retried task succeeds", retried["status"] == "succeeded",
              f"status={retried['status']} err={retried.get('error')}")
        _s, _h, czraw = http_request("GET", f"{base}/api/archives/{id_canc}/download", token)
        validate_zip(czraw, cancel_expected, "S5 retried ZIP contains all entries (incl. big file)")
        big_hash = hashlib.sha256(cancel_expected["00_big.bin"]).hexdigest()
        with zipfile.ZipFile(io.BytesIO(czraw)) as zf:
            archived_big = zf.read("00_big.bin")
        check("S5 big entry byte-identical", hashlib.sha256(archived_big).hexdigest() == big_hash)
        check("S5 exactly one ZIP for the retried task, no temp",
              (adir / f"{id_canc}.zip").exists() and not (adir / f".{id_canc}.tmp").exists()
              and len(list(adir.glob("*.zip"))) >= 1)

        # ---- Scenario 6: restart persistence ----------------------------
        st_r, vr, _ = json_call("POST", base, "/api/archives", token, {"path": "/restart"})
        id_rest = vr["id"] if vr else None
        wait_status(base, token, id_rest, want="succeeded", timeout=30)
        _s, _h, rz = http_request("GET", f"{base}/api/archives/{id_rest}/download", token)
        validate_zip(rz, restart_expected, "S6 pre-restart ZIP valid")
        pre_restart_zips = {p.name for p in adir.glob("*.zip")}

        srv.stop()
        print("server stopped; restarting with the same database and artifact dir ...", flush=True)
        srv2 = Server(binary, ws, port)
        srv2.start()
        token2 = srv2.login()
        base2 = srv2.base()
        rst, rv2, _ = json_call("GET", base2, f"/api/archives/{id_rest}", token2)
        check("S6 task record survives restart and stays succeeded",
              rst == 200 and rv2 and rv2["status"] == "succeeded",
              f"HTTP {rst} status={rv2 and rv2.get('status')}")
        _s, _h, rz2 = http_request("GET", f"{base2}/api/archives/{id_rest}/download", token2)
        check("S6 old archive claimable after restart (200)", _s == 200, f"HTTP {_s}")
        validate_zip(rz2, restart_expected, "S6 post-restart ZIP complete")
        post_zips = {p.name for p in (srv2.archive_dir()).glob("*.zip")}
        check("S6 restart produced no duplicate artifacts",
              pre_restart_zips == post_zips and f"{id_rest}.zip" in post_zips
              and not list((srv2.archive_dir()).glob("*.tmp")),
              f"pre={sorted(pre_restart_zips)} post={sorted(post_zips)}")

        # ---- Scenario 7: permission loss blocks the old archive --------
        st_p, vp, _ = json_call("POST", base2, "/api/archives", token2, {"path": "/perm"})
        id_perm = vp["id"] if vp else None
        wait_status(base2, token2, id_perm, want="succeeded", timeout=30)
        perm_payload = {"what": "user", "which": ["perm"], "data": {
            "id": 1, "username": "admin",
            "perm": {"admin": True, "download": False, "create": True, "modify": True,
                     "rename": True, "delete": True, "share": False, "execute": False}}}
        put_st, put_view, _ = json_call("PUT", base2, "/api/users/1", token2, perm_payload)
        check("S7 admin revokes Download permission (PUT 200)", put_st == 200,
              f"HTTP {put_st} body={str(put_view)[:120]}")
        ds7, _h7, _b7 = http_request("GET", f"{base2}/api/archives/{id_perm}/download", token2)
        check("S7 old archive cannot be claimed after permission loss (403)", ds7 == 403,
              f"HTTP {ds7}")
        perm_payload["data"]["perm"]["download"] = True
        perm_payload["data"]["perm"]["share"] = True
        json_call("PUT", base2, "/api/users/1", token2, perm_payload)
        ds8, _h8, _b8 = http_request("GET", f"{base2}/api/archives/{id_perm}/download", token2)
        check("S7 claim works again after permission restored (200)", ds8 == 200, f"HTTP {ds8}")
        srv = srv2  # for cleanup
    finally:
        srv.stop()

    passed = sum(1 for _n, ok, _d in RESULTS if ok)
    total = len(RESULTS)
    print(f"\n==== {passed}/{total} checks passed ====")
    report = {
        "uid": "492",
        "workspace": str(ws),
        "passed": passed,
        "total": total,
        "checks": [{"name": n, "ok": ok, "detail": d} for n, ok, d in RESULTS],
    }
    report_path = REPO_ROOT / "artifacts" / "archive-verify-report.json"
    try:
        report_path.parent.mkdir(parents=True, exist_ok=True)
        report_path.write_text(json.dumps(report, indent=2, ensure_ascii=False))
        print(f"report: {report_path}")
    except OSError as exc:
        print(f"could not write report: {exc}", file=sys.stderr)
    return 0 if passed == total else 1


if __name__ == "__main__":
    sys.exit(main())
