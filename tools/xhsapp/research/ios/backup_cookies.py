#!/usr/bin/env python3
"""Extract Xiaohongshu App cookies from a local iTunes/Finder iOS backup.

Usage:
    python backup_cookies.py <backup_dir> [--out <extract_dir>] [--domain-substr xingin]

The script reads Manifest.db (read-only), finds files that belong to the
Xiaohongshu app (com.xingin.discover), extracts interesting ones (cookie
stores, preferences plists, MMKV/SQLite databases) and decodes any
Cookies.binarycookies files it finds.
"""
import argparse
import json
import os
import shutil
import sqlite3
import struct
import sys
from datetime import datetime, timedelta

MAC_EPOCH = datetime(2001, 1, 1)


# --------------------------------------------------------------------------
# binarycookies parser
# --------------------------------------------------------------------------

def _cstr(buf, start, limit):
    if start < 0 or start >= limit:
        return None
    end = buf.find(b"\x00", start, limit)
    if end < 0:
        end = limit
    raw = buf[start:end]
    if not raw:
        return ""
    try:
        return raw.decode("utf-8")
    except UnicodeDecodeError:
        return raw.decode("latin-1", "replace")


def _read_cookie_record(buf, rec_start, page_start, rec_end):
    """Parse one cookie record. Offsets are usually record-relative; fall back
    to page-relative when record-relative does not point at printable data."""
    if rec_start + 36 > rec_end:
        return None
    (size, version, flags, has_port, domain_off, name_off, path_off,
     value_off, _end_of_line) = struct.unpack_from("<9I", buf, rec_start)

    if version not in (0, 1):
        return None

    def pick(off):
        cand = _cstr(buf, rec_start + off, rec_end)
        if cand is not None and (cand == "" or cand.isprintable()):
            return cand
        alt = _cstr(buf, page_start + off, rec_end)
        return alt

    domain = pick(domain_off)
    name = pick(name_off)
    path = pick(path_off)
    value = pick(value_off)
    if name is None or value is None:
        return None

    expiry = None
    if version == 1 and rec_start + 64 <= rec_end:
        _comment_off, _commenturl_off, expiry_d, _creation_d, _port = struct.unpack_from(
            "<IIddI", buf, rec_start + 36)
        try:
            if expiry_d > 0:
                expiry = (MAC_EPOCH + timedelta(seconds=expiry_d)).isoformat(sep=" ")
        except (OverflowError, OSError, ValueError):
            expiry = None

    return {
        "domain": domain or "",
        "name": name,
        "value": value,
        "path": path or "/",
        "secure": bool(flags & 0x1),
        "http_only": bool(flags & 0x4),
        "expires": expiry,
        "version": version,
    }


def parse_binarycookies(data):
    """Decode an Apple Cookies.binarycookies blob into a list of dicts."""
    if len(data) < 8 or data[:4] != b"cook":
        raise ValueError("not a binarycookies file (bad magic)")
    num_pages = struct.unpack_from(">I", data, 4)[0]
    if num_pages <= 0 or num_pages > 4096:
        raise ValueError("unreasonable page count %d" % num_pages)
    page_sizes = struct.unpack_from(">%dI" % num_pages, data, 8)
    cookies = []
    offset = 8 + 4 * num_pages
    for page_size in page_sizes:
        page = data[offset:offset + page_size]
        offset += page_size
        if len(page) < 8:
            continue
        # page header is 0x00000100 (big endian), then cookie count (LE)
        num_cookies = struct.unpack_from("<I", page, 4)[0]
        if num_cookies > 4096:
            continue
        for i in range(num_cookies):
            pos = 8 + 4 * i
            if pos + 4 > len(page):
                break
            cookie_off = struct.unpack_from("<I", page, pos)[0]
            if cookie_off >= len(page):
                continue
            rec_size = struct.unpack_from("<I", page, cookie_off)[0]
            rec_end = min(len(page), cookie_off + max(rec_size, 64))
            rec = _read_cookie_record(page, cookie_off, 0, rec_end)
            if rec:
                cookies.append(rec)
    return cookies


# --------------------------------------------------------------------------
# backup extraction
# --------------------------------------------------------------------------

INTERESTING_SUFFIXES = (
    "Cookies.binarycookies",
    ".plist",
    ".sqlite",
    ".db",
    ".mmkv",
    "crc",
)

SESSION_COOKIE_NAMES = (
    "sessionid", "sessionid_ss", "sid_tt", "uid_tt", "uid_tt_ss",
    "a1", "web_session", "customerClientId", "xsecappid", "acw_tc",
)


def _safe_rel(path):
    parts = [p for p in path.replace("\\", "/").split("/") if p not in ("", ".", "..")]
    return os.path.join(*parts) if parts else "file"


def extract_backup(backup_dir, out_dir, domain_substr):
    manifest = os.path.join(backup_dir, "Manifest.db")
    if not os.path.isfile(manifest):
        raise SystemExit("Manifest.db not found in %s (is this an iOS backup folder?)" % backup_dir)
    con = sqlite3.connect("file:%s?mode=ro" % manifest.replace("\\", "/"), uri=True)
    cur = con.cursor()
    rows = cur.execute(
        "SELECT fileID, domain, relativePath, flags FROM Files WHERE domain LIKE ?",
        ("%" + domain_substr + "%",),
    ).fetchall()
    con.close()
    if not rows:
        print("no files matched domain substring %r" % domain_substr)
        return [], []

    print("matched %d files for domain substring %r" % (len(rows), domain_substr))
    extracted = []
    cookies = []
    for file_id, domain, rel_path, flags in rows:
        if flags == 2 or not rel_path:
            continue
        src = os.path.join(backup_dir, file_id[:2], file_id)
        if not os.path.isfile(src):
            continue
        if rel_path.endswith("Cookies.binarycookies"):
            try:
                with open(src, "rb") as f:
                    parsed = parse_binarycookies(f.read())
                for c in parsed:
                    c["_domain"] = domain
                    c["_path"] = rel_path
                cookies.extend(parsed)
                print("  cookies: %s -> %s (%d)" % (domain, rel_path, len(parsed)))
            except Exception as exc:  # noqa: BLE001
                print("  ! failed to parse %s/%s: %s" % (domain, rel_path, exc))
        if rel_path.endswith(INTERESTING_SUFFIXES) or "cookie" in rel_path.lower():
            dst = os.path.join(out_dir, domain, _safe_rel(rel_path))
            os.makedirs(os.path.dirname(dst), exist_ok=True)
            shutil.copyfile(src, dst)
            extracted.append(dst)
    return extracted, cookies


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("backup_dir")
    ap.add_argument("--out", default=None, help="directory for extracted files")
    ap.add_argument("--domain-substr", default="xingin")
    ap.add_argument("--json", default=None, help="write parsed cookies as JSON")
    args = ap.parse_args()

    out_dir = args.out or os.path.join(os.path.dirname(os.path.abspath(args.backup_dir)), "xhs_backup_extract")
    extracted, cookies = extract_backup(args.backup_dir, out_dir, args.domain_substr)

    print("\nextracted %d files to %s" % (len(extracted), out_dir))
    if cookies:
        print("\nparsed %d cookies:" % len(cookies))
        for c in cookies:
            val = c["value"]
            shown = val if len(val) <= 12 else val[:6] + "..." + val[-4:]
            mark = "*" if c["name"] in SESSION_COOKIE_NAMES else " "
            print("  %s %-18s %-30s %s" % (mark, c["name"], c["domain"], shown))
        found = {c["name"]: c["value"] for c in cookies if c["name"] in SESSION_COOKIE_NAMES}
        print("\nsession cookie names present: %s" % (", ".join(sorted(found)) or "(none)"))
        if args.json:
            with open(args.json, "w", encoding="utf-8") as f:
                json.dump(cookies, f, ensure_ascii=False, indent=2)
            print("cookies JSON written: %s" % args.json)
    else:
        print("\nno Cookies.binarycookies found in this backup.")
        print("If the app keeps its session in the Keychain, an encrypted backup is required.")


if __name__ == "__main__":
    main()
