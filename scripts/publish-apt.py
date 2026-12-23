#!/usr/bin/env python3
"""Publishes a local APT staging directory (built by scripts/apt-repo.sh) to the
Cloudflare R2 bucket behind apt.db-branch.com without racing with concurrent
releases from sibling repositories.

  pool/**                      immutable, cached for a year; a file that is
                               already published with the same size is skipped
                               (a file name is never reused for other content)
  dists/**, db-branch.{asc,gpg}  cached for 60 s (they change on every release)

To prevent concurrent releases (core and db-branch-modules) from overwriting
each other's Packages indexes or leaving torn Release/Packages pairs:
  1. Upload pool/** and public keys once.
  2. Acquire an advisory lease (.apt-publish-lock.json) on origin with TTL.
  3. Read binary-{amd64,arm64}/Packages directly from R2 origin (bypassing CDN).
  4. Merge our new .deb stanzas into the live index in a temporary workspace
     (deduplicating identical Package/Version/Architecture entries and dropping
     discontinued packages), regenerate Packages.gz, Release, Release.gpg, and
     InRelease.
  5. Re-check origin Packages immediately before uploading dists/**; abort and
     retry if modified while building/signing.
  6. Upload Packages* first, Release / Release.gpg / InRelease last.
  7. Re-read origin (immediately and after a settle delay) to verify that all of
     our packages and every other package's latest version remain present,
     Release/InRelease/Packages hashes match, and GPG signatures verify against
     the pinned --key fingerprint. Retry with jittered backoff up to
     --max-attempts times; fail non-zero if still inconsistent.

usage: scripts/publish-apt.py <repo-dir> --key <gpg-fpr>
                              [--discontinued scripts/apt-discontinued-packages]
                              [--bucket db-branch-apt] [--prefix P]
                              [--public-url https://apt.db-branch.com]
                              [--local-store DIR]
                              [--max-attempts 5] [--settle-seconds 10]
                              [--delete [--confirm-delete]]

Needs CLOUDFLARE_API_TOKEN (R2 edit) and CLOUDFLARE_ACCOUNT_ID in the
environment, or a logged-in `wrangler`.
"""
import argparse
from concurrent.futures import ThreadPoolExecutor
import functools
import gzip
import hashlib
import json
import os
import posixpath
import random
import re
import shutil
import subprocess
import sys
import tempfile
import time
from typing import Callable, Dict, List, NamedTuple, Optional, Set, Tuple
import uuid

WRANGLER = "wrangler@4.160.0"  # pinned: the release job runs with secrets
ARCHES = ("amd64", "arm64")
LOCK_KEY = ".apt-publish-lock.json"


class Stanza(NamedTuple):
    package: str
    version: str
    architecture: str
    filename: str
    sha256: str
    raw: str


def _isdigit(c: str) -> bool:
    return "0" <= c <= "9"


def _char_order(c: str) -> int:
    if c == "~":
        return -1
    if ("A" <= c <= "Z") or ("a" <= c <= "z"):
        return ord(c)
    return ord(c) + 256


def _split_epoch(v: str) -> Tuple[int, str]:
    if ":" in v:
        e, rest = v.split(":", 1)
        if not re.fullmatch(r"[0-9]+", e):
            raise ValueError(f"invalid Debian epoch in {v!r}")
        return int(e), rest
    return 0, v


def _split_rev(v: str) -> Tuple[str, str]:
    if "-" in v:
        return v.rsplit("-", 1)
    return v, ""


def _part_cmp(a: str, b: str) -> int:
    ia, ib = 0, 0
    la, lb = len(a), len(b)
    while ia < la or ib < lb:
        while (ia < la and not _isdigit(a[ia])) or (ib < lb and not _isdigit(b[ib])):
            ca = _char_order(a[ia]) if ia < la and not _isdigit(a[ia]) else 0
            cb = _char_order(b[ib]) if ib < lb and not _isdigit(b[ib]) else 0
            if ca != cb:
                return -1 if ca < cb else 1
            if ia < la and not _isdigit(a[ia]):
                ia += 1
            if ib < lb and not _isdigit(b[ib]):
                ib += 1
        ja = ia
        while ja < la and _isdigit(a[ja]):
            ja += 1
        jb = ib
        while jb < lb and _isdigit(b[jb]):
            jb += 1
        na = int(a[ia:ja]) if ja > ia else 0
        nb = int(b[ib:jb]) if jb > ib else 0
        if na != nb:
            return -1 if na < nb else 1
        ia, ib = ja, jb
    return 0


def deb_cmp(a: str, b: str) -> int:
    """Compare two Debian package versions per Debian Policy section 5.6.12."""
    ea, ra = _split_epoch(a)
    eb, rb = _split_epoch(b)
    if ea != eb:
        return -1 if ea < eb else 1
    ua, deba = _split_rev(ra)
    ub, debb = _split_rev(rb)
    c = _part_cmp(ua, ub)
    if c != 0:
        return c
    return _part_cmp(deba, debb)


vkey = functools.cmp_to_key(deb_cmp)


def parse_stanzas(text: str) -> List[Stanza]:
    """Parse a Debian Packages index into validated Stanza records."""
    norm = text.replace("\r\n", "\n").strip()
    if not norm:
        return []
    out: List[Stanza] = []
    for block in re.split(r"\n[ \t]*\n+", norm):
        raw = block.strip("\n")
        if not raw.strip():
            continue
        fields: Dict[str, str] = {}
        current_key: Optional[str] = None
        for line in raw.split("\n"):
            if line[:1] in (" ", "\t"):
                if current_key is not None:
                    fields[current_key] = fields[current_key] + "\n" + line
                continue
            if ":" not in line:
                raise ValueError(f"malformed line in Packages stanza: {line!r}")
            k, v = line.split(":", 1)
            current_key = k.strip().lower()
            fields[current_key] = v.strip()
        pkg = fields.get("package", "")
        ver = fields.get("version", "")
        arch = fields.get("architecture", "")
        filename = fields.get("filename", "")
        sha256 = fields.get("sha256", "").lower()
        if not pkg or not ver or not arch or not filename or not sha256:
            raise ValueError(
                f"incomplete package stanza (package={pkg!r}, version={ver!r}, "
                f"architecture={arch!r}, filename={filename!r}, sha256={sha256!r})"
            )
        out.append(
            Stanza(
                package=pkg,
                version=ver,
                architecture=arch,
                filename=filename,
                sha256=sha256,
                raw=raw,
            )
        )
    return out


def load_discontinued(path: Optional[str]) -> Set[str]:
    if not path:
        return set()
    names: Set[str] = set()
    with open(path, "r", encoding="utf-8") as fh:
        for line in fh:
            cleaned = line.split("#", 1)[0].strip()
            if cleaned:
                names.add(cleaned)
    return names


def merge_packages(existing_text: str, new_text: str, discontinued: Optional[Set[str]] = None) -> str:
    """Merge existing and new Packages indexes, deduplicating (Package, Version, Architecture)."""
    drop = discontinued or set()
    by_key: Dict[Tuple[str, str, str], Stanza] = {}
    for s in parse_stanzas(existing_text):
        if s.package in drop:
            continue
        by_key[(s.package, s.version, s.architecture)] = s
    for s in parse_stanzas(new_text):
        if s.package in drop:
            continue
        by_key[(s.package, s.version, s.architecture)] = s
    if not by_key:
        return ""
    ordered = sorted(
        by_key.values(),
        key=lambda s: (s.package, vkey(s.version), s.architecture, s.filename),
    )
    return "\n\n".join(s.raw for s in ordered) + "\n"


def latest_versions_by_pkg_arch(
    stanzas: List[Stanza], discontinued: Optional[Set[str]] = None
) -> Dict[Tuple[str, str], str]:
    drop = discontinued or set()
    latest: Dict[Tuple[str, str], str] = {}
    for s in stanzas:
        if s.package in drop:
            continue
        key = (s.package, s.architecture)
        prev = latest.get(key)
        if prev is None or deb_cmp(s.version, prev) > 0:
            latest[key] = s.version
    return latest


def parse_release_sha256(release_text: str) -> Dict[str, Tuple[str, int]]:
    entries: Dict[str, Tuple[str, int]] = {}
    in_sha256 = False
    for line in release_text.replace("\r\n", "\n").split("\n"):
        if not line:
            continue
        if line[0] not in (" ", "\t"):
            in_sha256 = line.strip() == "SHA256:"
            continue
        if in_sha256:
            parts = line.split()
            if len(parts) == 3 and parts[1].isdigit():
                entries[parts[2]] = (parts[0].lower(), int(parts[1]))
    return entries


def extract_clearsigned_body(inrelease_text: str) -> str:
    lines = inrelease_text.replace("\r\n", "\n").split("\n")
    try:
        start = lines.index("-----BEGIN PGP SIGNED MESSAGE-----")
    except ValueError as exc:
        raise ValueError("missing PGP SIGNED MESSAGE header") from exc
    i = start + 1
    while i < len(lines) and lines[i].strip() != "":
        i += 1
    if i >= len(lines):
        raise ValueError("missing blank line after PGP SIGNED MESSAGE header")
    i += 1
    try:
        sig_idx = lines.index("-----BEGIN PGP SIGNATURE-----", i)
    except ValueError as exc:
        raise ValueError("missing PGP SIGNATURE footer") from exc
    body_lines = [ln[2:] if ln.startswith("- ") else ln for ln in lines[i:sig_idx]]
    return "\n".join(body_lines)


def verify_origin_state(
    fetched: Dict[str, Optional[bytes]],
    new_stanzas_by_arch: Dict[str, List[Stanza]],
    pre_latest_by_arch: Dict[str, Dict[Tuple[str, str], str]],
    discontinued: Optional[Set[str]] = None,
    gpg_verify: Optional[Callable[[bytes, bytes, bytes], Optional[str]]] = None,
) -> List[str]:
    """Verify origin files contain our release, all prior packages' latest versions, and valid hashes."""
    errors: List[str] = []
    rel_bytes = fetched.get("dists/stable/Release")
    rel_gpg_bytes = fetched.get("dists/stable/Release.gpg")
    inrel_bytes = fetched.get("dists/stable/InRelease")
    if not rel_bytes:
        errors.append("missing dists/stable/Release on origin")
        return errors
    if not rel_gpg_bytes:
        errors.append("missing dists/stable/Release.gpg on origin")
    if not inrel_bytes:
        errors.append("missing dists/stable/InRelease on origin")

    rel_text = rel_bytes.decode("utf-8", errors="replace").replace("\r\n", "\n")
    release_hashes = parse_release_sha256(rel_text)
    if inrel_bytes:
        try:
            body = extract_clearsigned_body(inrel_bytes.decode("utf-8", errors="replace"))
            if body.rstrip("\n") != rel_text.rstrip("\n"):
                errors.append("InRelease signed body does not match Release")
        except ValueError as exc:
            errors.append(f"invalid InRelease: {exc}")

    if gpg_verify and rel_gpg_bytes and inrel_bytes:
        if sig_err := gpg_verify(rel_bytes, rel_gpg_bytes, inrel_bytes):
            errors.append(sig_err)

    for arch in ARCHES:
        pkg_rel = f"dists/stable/main/binary-{arch}/Packages"
        gz_rel = f"{pkg_rel}.gz"
        pkg_bytes = fetched.get(pkg_rel)
        gz_bytes = fetched.get(gz_rel)
        if pkg_bytes is None:
            errors.append(f"missing {pkg_rel} on origin")
            continue
        if gz_bytes is None:
            errors.append(f"missing {gz_rel} on origin")
        else:
            try:
                if gzip.decompress(gz_bytes) != pkg_bytes:
                    errors.append(f"{gz_rel} does not decompress to {pkg_rel}")
            except OSError as exc:
                errors.append(f"corrupt {gz_rel}: {exc}")

        for rel_key, data in ((f"main/binary-{arch}/Packages", pkg_bytes), (f"main/binary-{arch}/Packages.gz", gz_bytes)):
            if data is None:
                continue
            want = release_hashes.get(rel_key)
            got = (hashlib.sha256(data).hexdigest(), len(data))
            if want != got:
                errors.append(f"Release SHA256 mismatch for {rel_key}: want {want}, got {got}")

        try:
            origin_stanzas = parse_stanzas(pkg_bytes.decode("utf-8"))
        except ValueError as exc:
            errors.append(f"corrupt {pkg_rel}: {exc}")
            continue

        origin_by_key = {(s.package, s.version, s.architecture): s for s in origin_stanzas}
        for want_s in new_stanzas_by_arch.get(arch, []):
            got_s = origin_by_key.get((want_s.package, want_s.version, want_s.architecture))
            if got_s is None:
                errors.append(
                    f"published package missing from {pkg_rel}: {want_s.package} {want_s.version} ({want_s.architecture})"
                )
            elif want_s.sha256 != got_s.sha256:
                errors.append(
                    f"published package SHA256 mismatch in {pkg_rel}: {want_s.package} {want_s.version}"
                )

        origin_latest = latest_versions_by_pkg_arch(origin_stanzas, discontinued)
        for key, pre_ver in pre_latest_by_arch.get(arch, {}).items():
            cur_ver = origin_latest.get(key)
            if cur_ver is None:
                errors.append(f"existing package disappeared from {pkg_rel}: {key[0]} ({key[1]}) {pre_ver}")
            elif deb_cmp(cur_ver, pre_ver) < 0:
                errors.append(
                    f"existing package regressed in {pkg_rel}: {key[0]} ({key[1]}) {cur_ver} < {pre_ver}"
                )

    return errors


def rels(repo):
    out = []
    for d, _, fs in os.walk(repo):
        for f in fs:
            out.append(os.path.relpath(os.path.join(d, f), repo).replace(os.sep, "/"))
    return sorted(out)


def index_sort_key(rel):
    base = posixpath.basename(rel.replace(os.sep, "/"))
    if base == "InRelease":
        rank = 3
    elif base == "Release.gpg":
        rank = 2
    elif base == "Release":
        rank = 1
    else:
        rank = 0
    return (rank, rel)


def sort_rest(files):
    return sorted((r for r in files if not r.startswith("pool/")), key=index_sort_key)


def obj(bucket, prefix, rel):
    return f"{bucket}/{prefix + '/' if prefix else ''}{rel}"


def published_size(public, rel):
    """Size of the published file, or -1 (unknown or missing). Uses curl so the
    answer does not depend on this Python's certificate store."""
    # Cloudflare answers 403 to some default User-Agents.
    r = subprocess.run(["curl", "-sI", "-A", "db-branch-publish/1.0", "--max-time", "30", f"{public}/{rel}"], capture_output=True, text=True)
    if r.returncode != 0:
        print(f"warning: could not check {rel} ({r.stderr.strip() or 'curl exit ' + str(r.returncode)}); uploading it", file=sys.stderr)
        return -1
    status, size = 0, -1
    for line in r.stdout.splitlines():
        if line.upper().startswith("HTTP/"):
            parts = line.split()
            status = int(parts[1]) if len(parts) > 1 and parts[1].isdigit() else 0
        elif line.lower().startswith("content-length:"):
            try:
                size = int(line.split(":", 1)[1].strip())
            except ValueError:
                size = -1
    return size if status == 200 else -1


class R2Storage:
    def __init__(self, bucket: str, prefix: str, public_url: str):
        self.bucket = bucket
        self.prefix = prefix
        self.public_url = public_url
        self._ready = False

    def ensure_ready(self) -> None:
        if self._ready:
            return
        r = subprocess.run(["npx", "--yes", WRANGLER, "--version"], capture_output=True, text=True)
        if r.returncode != 0:
            raise RuntimeError(f"wrangler --version failed:\n{r.stderr[-600:]}")
        self._ready = True

    def get(self, rel: str) -> Optional[bytes]:
        self.ensure_ready()
        fd, tmp_path = tempfile.mkstemp(prefix="r2-get-")
        os.close(fd)
        try:
            r = subprocess.run(
                ["npx", "--yes", WRANGLER, "r2", "object", "get", obj(self.bucket, self.prefix, rel), "--file", tmp_path, "--remote"],
                capture_output=True,
                text=True,
            )
            if r.returncode != 0:
                msg = (r.stderr + "\n" + r.stdout).lower()
                if "the specified key does not exist" in msg:
                    return None
                raise RuntimeError(f"wrangler get {rel} failed:\n{r.stderr[-600:]}")
            with open(tmp_path, "rb") as fh:
                return fh.read()
        finally:
            try:
                os.unlink(tmp_path)
            except FileNotFoundError:
                pass

    def put(self, rel: str, data: bytes, cache_control: str) -> None:
        self.ensure_ready()
        fd, tmp_path = tempfile.mkstemp(prefix="r2-put-")
        try:
            with os.fdopen(fd, "wb") as fh:
                fh.write(data)
            r = subprocess.run(
                [
                    "npx", "--yes", WRANGLER, "r2", "object", "put",
                    obj(self.bucket, self.prefix, rel),
                    "--file", tmp_path,
                    "--cache-control", cache_control,
                    "--remote",
                ],
                capture_output=True,
                text=True,
            )
            if r.returncode != 0:
                raise RuntimeError(f"wrangler put {rel} failed:\n{r.stderr[-600:]}")
        finally:
            try:
                os.unlink(tmp_path)
            except FileNotFoundError:
                pass

    def delete(self, rel: str) -> None:
        self.ensure_ready()
        r = subprocess.run(
            ["npx", "--yes", WRANGLER, "r2", "object", "delete", obj(self.bucket, self.prefix, rel), "--remote"],
            capture_output=True,
            text=True,
        )
        if r.returncode != 0:
            raise RuntimeError(f"wrangler delete {rel} failed:\n{r.stderr[-600:]}")

    def pool_size(self, rel: str) -> int:
        return published_size(self.public_url, rel)


class LocalDirStorage:
    """Local filesystem store simulating R2 origin for deterministic tests."""

    def __init__(self, root: str, hook: Optional[Callable[[str, str, Optional[bytes]], None]] = None):
        self.root = os.path.abspath(root)
        self.hook = hook

    def ensure_ready(self) -> None:
        os.makedirs(self.root, exist_ok=True)

    def _path(self, rel: str) -> str:
        clean = posixpath.normpath(rel.replace(os.sep, "/")).lstrip("/")
        if clean.startswith("..") or os.path.isabs(clean):
            raise ValueError(f"invalid object key: {rel!r}")
        full = os.path.abspath(os.path.join(self.root, clean))
        if not (full == self.root or full.startswith(self.root + os.sep)):
            raise ValueError(f"path escape: {rel!r}")
        return full

    def get(self, rel: str) -> Optional[bytes]:
        if self.hook:
            self.hook("get", rel, None)
        path = self._path(rel)
        try:
            with open(path, "rb") as fh:
                return fh.read()
        except FileNotFoundError:
            return None

    def put(self, rel: str, data: bytes, cache_control: str) -> None:
        del cache_control
        if self.hook:
            self.hook("put", rel, data)
        path = self._path(rel)
        os.makedirs(os.path.dirname(path), exist_ok=True)
        fd, tmp = tempfile.mkstemp(dir=os.path.dirname(path), prefix=".tmp-")
        try:
            with os.fdopen(fd, "wb") as fh:
                fh.write(data)
            os.replace(tmp, path)
        except BaseException:
            try:
                os.unlink(tmp)
            except FileNotFoundError:
                pass
            raise

    def delete(self, rel: str) -> None:
        if self.hook:
            self.hook("delete", rel, None)
        try:
            os.unlink(self._path(rel))
        except FileNotFoundError:
            pass

    def pool_size(self, rel: str) -> int:
        try:
            return os.path.getsize(self._path(rel))
        except FileNotFoundError:
            return -1


def _run_gpg(key: str, passphrase: Optional[str], args: List[str]) -> None:
    cmd = ["gpg", "--batch", "--yes"]
    stdin_bytes: Optional[bytes] = None
    if passphrase:
        cmd += ["--pinentry-mode", "loopback", "--passphrase-fd", "0"]
        stdin_bytes = (passphrase + "\n").encode("utf-8")
    cmd += ["--local-user", key, *args]
    r = subprocess.run(cmd, input=stdin_bytes, capture_output=True)
    if r.returncode != 0:
        raise RuntimeError(f"gpg {' '.join(args)} failed:\n{r.stderr.decode(errors='replace')}")


def build_and_sign_release(repo_dir: str, key: str, passphrase: Optional[str] = None) -> None:
    """Regenerate Release, Release.gpg, and InRelease from dists/stable/main/binary-*/Packages*."""
    dists_stable = os.path.join(repo_dir, "dists", "stable")
    rel_path = os.path.join(dists_stable, "Release")
    rel_new = os.path.join(dists_stable, "Release.new")
    rel_gpg = os.path.join(dists_stable, "Release.gpg")
    inrel = os.path.join(dists_stable, "InRelease")
    for stale in (rel_path, rel_new, rel_gpg, inrel):
        try:
            os.unlink(stale)
        except FileNotFoundError:
            pass

    r = subprocess.run(
        [
            "apt-ftparchive",
            "-o", "APT::FTPArchive::Release::Origin=db-branch",
            "-o", "APT::FTPArchive::Release::Label=db-branch",
            "-o", "APT::FTPArchive::Release::Suite=stable",
            "-o", "APT::FTPArchive::Release::Codename=stable",
            "-o", "APT::FTPArchive::Release::Architectures=amd64 arm64",
            "-o", "APT::FTPArchive::Release::Components=main",
            "-o", "APT::FTPArchive::Release::Description=db-branch: instant database branches on ZFS",
            "release",
            "dists/stable",
        ],
        cwd=repo_dir,
        capture_output=True,
    )
    if r.returncode != 0:
        raise RuntimeError(f"apt-ftparchive release failed:\n{r.stderr.decode(errors='replace')}")
    with open(rel_new, "wb") as fh:
        fh.write(r.stdout)
    os.replace(rel_new, rel_path)

    _run_gpg(key, passphrase, ["--clearsign", "-o", inrel, rel_path])
    _run_gpg(key, passphrase, ["--armor", "--detach-sign", "-o", rel_gpg, rel_path])


def _validsig_matches(status_output: str, expected_fpr: str) -> bool:
    want = expected_fpr.replace(" ", "").upper()
    for line in status_output.splitlines():
        if line.startswith("[GNUPG:] VALIDSIG "):
            fields = line.split()
            # VALIDSIG <sig_fpr> <date> <ts> <expire> <ver> <res> <pk_algo> <hash_algo> <sig_class> [<primary_fpr>]
            candidates = [fields[2].upper()] if len(fields) > 2 else []
            if len(fields) > 11:
                candidates.append(fields[11].upper())
            if want in candidates:
                return True
    return False


def make_gpg_verifier(expected_key: str) -> Callable[[bytes, bytes, bytes], Optional[str]]:
    """Return a verifier that isolates the expected public key and checks VALIDSIG fingerprint."""
    def _verify(rel_bytes: bytes, rel_gpg_bytes: bytes, inrel_bytes: bytes) -> Optional[str]:
        exp = subprocess.run(["gpg", "--batch", "--export", expected_key], capture_output=True)
        if exp.returncode != 0 or not exp.stdout:
            return f"failed to export expected key {expected_key} for verification"
        with tempfile.TemporaryDirectory(prefix="apt-verify-") as td:
            gnupg_iso = os.path.join(td, "gnupg")
            os.makedirs(gnupg_iso, mode=0o700)
            env = dict(os.environ, GNUPGHOME=gnupg_iso)
            imp = subprocess.run(["gpg", "--batch", "--import"], input=exp.stdout, env=env, capture_output=True)
            if imp.returncode != 0:
                return f"failed to import isolated public key {expected_key}"
            rel_p = os.path.join(td, "Release")
            gpg_p = os.path.join(td, "Release.gpg")
            in_p = os.path.join(td, "InRelease")
            with open(rel_p, "wb") as fh:
                fh.write(rel_bytes)
            with open(gpg_p, "wb") as fh:
                fh.write(rel_gpg_bytes)
            with open(in_p, "wb") as fh:
                fh.write(inrel_bytes)
            r1 = subprocess.run(
                ["gpg", "--batch", "--status-fd", "1", "--verify", gpg_p, rel_p],
                env=env, capture_output=True, text=True,
            )
            if r1.returncode != 0 or not _validsig_matches(r1.stdout, expected_key):
                return f"Release.gpg signature verification failed for key {expected_key}: {r1.stderr.strip()}"
            r2 = subprocess.run(
                ["gpg", "--batch", "--status-fd", "1", "--verify", in_p],
                env=env, capture_output=True, text=True,
            )
            if r2.returncode != 0 or not _validsig_matches(r2.stdout, expected_key):
                return f"InRelease signature verification failed for key {expected_key}: {r2.stderr.strip()}"
        return None

    return _verify


def _compress_gzip(data: bytes) -> bytes:
    return gzip.compress(data, compresslevel=9, mtime=0)


def _fetch_origin_index_files(storage) -> Dict[str, Optional[bytes]]:
    keys = [
        *(f"dists/stable/main/binary-{arch}/Packages" for arch in ARCHES),
        *(f"dists/stable/main/binary-{arch}/Packages.gz" for arch in ARCHES),
        "dists/stable/Release",
        "dists/stable/Release.gpg",
        "dists/stable/InRelease",
    ]
    storage.ensure_ready()
    with ThreadPoolExecutor(max_workers=len(keys)) as ex:
        results = list(ex.map(storage.get, keys))
    return dict(zip(keys, results))


def _upload_index_files(storage, work_dir: str) -> None:
    storage.ensure_ready()
    pkg_files = [
        *(f"dists/stable/main/binary-{arch}/Packages" for arch in ARCHES),
        *(f"dists/stable/main/binary-{arch}/Packages.gz" for arch in ARCHES),
    ]
    cc = "public, max-age=60"
    with ThreadPoolExecutor(max_workers=len(pkg_files)) as ex:
        futs = [
            ex.submit(storage.put, rel, open(os.path.join(work_dir, rel), "rb").read(), cc)
            for rel in pkg_files
        ]
        errors = []
        for fut in futs:
            try:
                fut.result()
            except Exception as exc:
                errors.append(str(exc))
        if errors:
            raise RuntimeError(f"parallel index upload failed: {'; '.join(errors)}")
    for rel in ("dists/stable/Release", "dists/stable/Release.gpg", "dists/stable/InRelease"):
        with open(os.path.join(work_dir, rel), "rb") as fh:
            storage.put(rel, fh.read(), cc)


def _sleep_backoff(base_delay: float, max_delay: float, attempt: int, rng: random.Random) -> None:
    if max_delay <= 0 or base_delay <= 0:
        return
    cap = min(base_delay * attempt, max_delay)
    lo = min(cap * 0.5, base_delay * 0.5)
    delay = rng.uniform(lo, cap)
    if delay > 0:
        time.sleep(delay)


def _try_acquire_lease(
    storage, owner: str, ttl_seconds: float, confirm_seconds: float
) -> bool:
    now = time.time()
    raw = storage.get(LOCK_KEY)
    if raw is not None:
        try:
            cur = json.loads(raw.decode("utf-8"))
            if cur.get("owner") != owner and float(cur.get("expires_at", 0)) > now:
                return False
        except (ValueError, TypeError, UnicodeDecodeError):
            pass
    payload = json.dumps({"owner": owner, "expires_at": now + ttl_seconds}).encode("utf-8")
    storage.put(LOCK_KEY, payload, "no-store")
    if confirm_seconds > 0:
        time.sleep(confirm_seconds)
    check = storage.get(LOCK_KEY)
    if check is None:
        return False
    try:
        cur = json.loads(check.decode("utf-8"))
        return cur.get("owner") == owner
    except (ValueError, TypeError, UnicodeDecodeError):
        return False


def _acquire_lease_with_wait(
    storage,
    owner: str,
    ttl_seconds: float,
    confirm_seconds: float,
    poll_base: float,
    poll_max: float,
    rng: random.Random,
) -> bool:
    deadline = time.monotonic() + ttl_seconds
    step = 0
    while True:
        if _try_acquire_lease(storage, owner, ttl_seconds, confirm_seconds):
            return True
        if time.monotonic() >= deadline:
            return False
        step += 1
        if poll_max > 0 and poll_base > 0:
            cap = min(poll_base, poll_max)
            time.sleep(rng.uniform(cap * 0.5, cap))
        elif confirm_seconds > 0:
            time.sleep(confirm_seconds)
        else:
            time.sleep(0.02)


def _release_lease(storage, owner: str) -> None:
    try:
        raw = storage.get(LOCK_KEY)
        if raw is None:
            return
        cur = json.loads(raw.decode("utf-8"))
        if cur.get("owner") == owner:
            storage.delete(LOCK_KEY)
    except Exception:
        pass


def publish_repo(
    repo_dir: str,
    storage,
    gpg_key: str,
    gpg_passphrase: Optional[str] = None,
    discontinued: Optional[Set[str]] = None,
    max_attempts: int = 5,
    retry_base_delay: float = 15.0,
    retry_max_delay: float = 35.0,
    settle_seconds: float = 3.0,
    lease_ttl_seconds: float = 120.0,
    lease_confirm_seconds: float = 0.5,
    build_and_sign: Optional[Callable[[str, str, Optional[str]], None]] = None,
    gpg_verify: Optional[Callable[[bytes, bytes, bytes], Optional[str]]] = None,
    rng: Optional[random.Random] = None,
) -> Dict[str, int]:
    """Publish repo_dir to storage with lease serialization, merge, signing, and origin verification."""
    if max_attempts < 1:
        raise ValueError("max_attempts must be >= 1")
    repo_dir = os.path.abspath(repo_dir)
    drop = discontinued or set()
    builder = build_and_sign or build_and_sign_release
    verifier = gpg_verify if gpg_verify is not None else make_gpg_verifier(gpg_key)
    rand = rng or random.Random()
    owner = uuid.uuid4().hex

    files = rels(repo_dir)
    pool = [r for r in files if r.startswith("pool/")]
    key_files = [r for r in files if r in ("db-branch.asc", "db-branch.gpg")]

    new_stanzas_by_arch: Dict[str, List[Stanza]] = {}
    new_text_by_arch: Dict[str, str] = {}
    for arch in ARCHES:
        p = os.path.join(repo_dir, f"dists/stable/main/binary-{arch}/Packages")
        text = open(p, "r", encoding="utf-8").read() if os.path.exists(p) else ""
        stanzas = [s for s in parse_stanzas(text) if s.package not in drop]
        new_stanzas_by_arch[arch] = stanzas
        new_text_by_arch[arch] = ("\n\n".join(s.raw for s in stanzas) + "\n") if stanzas else ""

    # Phase 1: upload immutable pool files and public keys once (retrying transient errors).
    storage.ensure_ready()
    new_pool = skipped_pool = 0
    for r in pool:
        path = os.path.join(repo_dir, r)
        for p_try in range(1, max_attempts + 1):
            try:
                if storage.pool_size(r) == os.path.getsize(path):
                    skipped_pool += 1
                    break
                with open(path, "rb") as fh:
                    storage.put(r, fh.read(), "public, max-age=31536000, immutable")
                new_pool += 1
                print("uploaded", r)
                break
            except (RuntimeError, OSError) as exc:
                if p_try >= max_attempts:
                    raise RuntimeError(f"failed uploading pool file {r}: {exc}") from exc
                _sleep_backoff(min(retry_base_delay, 2.0), min(retry_max_delay, 5.0), p_try, rand)
    for r in key_files:
        path = os.path.join(repo_dir, r)
        for k_try in range(1, max_attempts + 1):
            try:
                with open(path, "rb") as fh:
                    storage.put(r, fh.read(), "public, max-age=60")
                print("uploaded", r)
                break
            except (RuntimeError, OSError) as exc:
                if k_try >= max_attempts:
                    raise RuntimeError(f"failed uploading key file {r}: {exc}") from exc
                _sleep_backoff(min(retry_base_delay, 2.0), min(retry_max_delay, 5.0), k_try, rand)

    # Phase 2: lease -> read origin -> merge in temp dir -> sign -> freshness check -> upload -> verify -> settle.
    last_errors: List[str] = []
    for attempt in range(1, max_attempts + 1):
        lease_held = False
        try:
            if lease_ttl_seconds > 0:
                poll_base = min(retry_base_delay, 10.0) if retry_base_delay > 0 else 0.05
                poll_max = min(retry_max_delay, 15.0) if retry_max_delay > 0 else 0.1
                if not _acquire_lease_with_wait(
                    storage, owner, lease_ttl_seconds, lease_confirm_seconds, poll_base, poll_max, rand
                ):
                    last_errors = ["timed out waiting for concurrent publish lease on origin"]
                    print(f"attempt {attempt}/{max_attempts}: {last_errors[0]}; retrying", file=sys.stderr)
                    continue
                lease_held = True

            with tempfile.TemporaryDirectory(prefix="apt-merge-") as work_dir:
                pre_bytes: Dict[str, bytes] = {}
                pre_latest: Dict[str, Dict[Tuple[str, str], str]] = {}
                for arch in ARCHES:
                    raw_b = storage.get(f"dists/stable/main/binary-{arch}/Packages")
                    pre_bytes[arch] = raw_b if raw_b is not None else b""
                    pre_stanzas = parse_stanzas(pre_bytes[arch].decode("utf-8"))
                    pre_latest[arch] = latest_versions_by_pkg_arch(pre_stanzas, drop)

                    merged = merge_packages(pre_bytes[arch].decode("utf-8"), new_text_by_arch[arch], drop)
                    merged_bytes = merged.encode("utf-8")
                    pkg_out = os.path.join(work_dir, f"dists/stable/main/binary-{arch}/Packages")
                    gz_out = f"{pkg_out}.gz"
                    os.makedirs(os.path.dirname(pkg_out), exist_ok=True)
                    with open(pkg_out, "wb") as fh:
                        fh.write(merged_bytes)
                    with open(gz_out, "wb") as fh:
                        fh.write(_compress_gzip(merged_bytes))

                builder(work_dir, gpg_key, gpg_passphrase)

                # Abort before writing if origin changed while merging/signing.
                changed = False
                for arch in ARCHES:
                    cur_b = storage.get(f"dists/stable/main/binary-{arch}/Packages")
                    cur_norm = cur_b if cur_b is not None else b""
                    if cur_norm != pre_bytes[arch]:
                        changed = True
                        break
                if changed:
                    last_errors = ["origin Packages changed before upload"]
                    print(f"attempt {attempt}/{max_attempts}: {last_errors[0]}; retrying", file=sys.stderr)
                else:
                    _upload_index_files(storage, work_dir)
                    fetched = _fetch_origin_index_files(storage)
                    errors = verify_origin_state(fetched, new_stanzas_by_arch, pre_latest, drop, verifier)
                    if not errors and settle_seconds > 0:
                        time.sleep(settle_seconds)
                        fetched = _fetch_origin_index_files(storage)
                        errors = verify_origin_state(fetched, new_stanzas_by_arch, pre_latest, drop, verifier)

                    if not errors:
                        print(
                            f"done (attempt {attempt}/{max_attempts}): {new_pool} new pool files, "
                            f"{skipped_pool} already published, verified origin indexes"
                        )
                        return {"attempts": attempt, "new_pool": new_pool, "skipped_pool": skipped_pool}

                    last_errors = errors
                    print(
                        f"attempt {attempt}/{max_attempts} verification failed: {'; '.join(errors)}",
                        file=sys.stderr,
                    )
        except (RuntimeError, OSError, ValueError) as exc:
            last_errors = [str(exc)]
            print(f"attempt {attempt}/{max_attempts} error: {exc}", file=sys.stderr)
        finally:
            if lease_held:
                _release_lease(storage, owner)

        if attempt < max_attempts:
            _sleep_backoff(retry_base_delay, retry_max_delay, attempt, rand)

    raise RuntimeError(
        f"failed to publish APT indexes after {max_attempts} attempts: {'; '.join(last_errors)}"
    )


def main(argv=None):
    ap = argparse.ArgumentParser()
    ap.add_argument("repo")
    ap.add_argument("--key", default=os.environ.get("APT_KEY", ""))
    ap.add_argument("--discontinued", default=None)
    ap.add_argument("--bucket", default="db-branch-apt")
    ap.add_argument("--prefix", default="")
    ap.add_argument("--public-url", default="https://apt.db-branch.com")
    ap.add_argument("--local-store", default="")
    ap.add_argument("--max-attempts", type=int, default=5)
    ap.add_argument("--retry-base-delay", type=float, default=15.0)
    ap.add_argument("--retry-max-delay", type=float, default=35.0)
    ap.add_argument("--settle-seconds", type=float, default=3.0)
    ap.add_argument("--lease-ttl-seconds", type=float, default=120.0)
    ap.add_argument("--lease-confirm-seconds", type=float, default=0.5)
    ap.add_argument("--delete", action="store_true")
    ap.add_argument("--confirm-delete", action="store_true")
    a = ap.parse_args(argv)

    repo = os.path.abspath(a.repo)
    prefix = a.prefix.strip("/")
    public = a.public_url.rstrip("/") + ("/" + prefix if prefix else "")
    storage = LocalDirStorage(a.local_store) if a.local_store else R2Storage(a.bucket, prefix, public)

    if a.delete:
        if not prefix and not a.local_store and not a.confirm_delete:
            sys.exit("refusing to delete from root production prefix without --confirm-delete")
        files = rels(repo)
        pool = [r for r in files if r.startswith("pool/")]
        rest = sort_rest(files)
        for r in pool + rest:
            storage.delete(r)
            print("deleted", obj(a.bucket, prefix, r))
        return

    if not a.key:
        sys.exit("missing --key (or APT_KEY) for signing merged Release/InRelease")

    discontinued_path = a.discontinued
    if discontinued_path is None:
        candidate = os.path.join(os.path.dirname(os.path.abspath(__file__)), "apt-discontinued-packages")
        if os.path.exists(candidate):
            discontinued_path = candidate
    discontinued = load_discontinued(discontinued_path)

    try:
        publish_repo(
            repo_dir=repo,
            storage=storage,
            gpg_key=a.key,
            gpg_passphrase=os.environ.get("GPG_PASSPHRASE") or None,
            discontinued=discontinued,
            max_attempts=a.max_attempts,
            retry_base_delay=a.retry_base_delay,
            retry_max_delay=a.retry_max_delay,
            settle_seconds=a.settle_seconds,
            lease_ttl_seconds=a.lease_ttl_seconds,
            lease_confirm_seconds=a.lease_confirm_seconds,
        )
    except RuntimeError as exc:
        sys.exit(str(exc))


if __name__ == "__main__":
    main()
