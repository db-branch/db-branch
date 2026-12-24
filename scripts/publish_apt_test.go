package scripts_test

import (
	"os/exec"
	"strings"
	"testing"
)

func TestPublishApt_Packagesの後にReleaseとReleaseGpgとInReleaseの順で並べる(t *testing.T) {
	py := `
import importlib.util, pathlib
spec = importlib.util.spec_from_file_location("publish_apt", pathlib.Path("publish-apt.py"))
mod = importlib.util.module_from_spec(spec)
spec.loader.exec_module(mod)
files = [
    "dists/stable/InRelease",
    "dists/stable/Release",
    "dists/stable/Release.gpg",
    "dists/stable/main/binary-amd64/Packages.gz",
    "dists/stable/main/binary-arm64/Packages",
    "db-branch.asc",
]
print("\n".join(mod.sort_rest(files)))
`
	out, err := exec.Command("python3", "-B", "-c", py).CombinedOutput()
	if err != nil {
		t.Fatalf("python3 failed: %v\n%s", err, out)
	}
	got := strings.Split(strings.TrimSpace(string(out)), "\n")
	want := []string{
		"db-branch.asc",
		"dists/stable/main/binary-amd64/Packages.gz",
		"dists/stable/main/binary-arm64/Packages",
		"dists/stable/Release",
		"dists/stable/Release.gpg",
		"dists/stable/InRelease",
	}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("sort_rest = %v, want %v", got, want)
	}
}

func TestPublishApt_Packagesのstanza解析と重複除去マージ(t *testing.T) {
	py := `
import importlib.util, pathlib
spec = importlib.util.spec_from_file_location("publish_apt", pathlib.Path("publish-apt.py"))
mod = importlib.util.module_from_spec(spec)
spec.loader.exec_module(mod)

existing = """Package: db-branch
Version: 0.8.0
Architecture: amd64
Filename: pool/main/d/db-branch/db-branch_0.8.0_amd64.deb
SHA256: old800
Description: old core
 second line

Package: db-branch-auth
Version: 0.1.14
Architecture: amd64
Filename: pool/main/d/db-branch-auth/db-branch-auth_0.1.14_amd64.deb
SHA256: auth14old

Package: db-branch-anon
Version: 0.2.7
Architecture: amd64
Filename: pool/main/d/db-branch-anon/db-branch-anon_0.2.7_amd64.deb
SHA256: anon27
"""

new_pkgs = """Package: db-branch
Version: 0.8.1
Architecture: amd64
Filename: pool/main/d/db-branch/db-branch_0.8.1_amd64.deb
SHA256: new801

Package: db-branch-auth
Version: 0.1.14
Architecture: amd64
Filename: pool/main/d/db-branch-auth/db-branch-auth_0.1.14_amd64.deb
SHA256: auth14new
"""

merged = mod.merge_packages(existing, new_pkgs, discontinued={"db-branch-anon"})
stanzas = mod.parse_stanzas(merged)
by_key = {(s.package, s.version, s.architecture): s for s in stanzas}
assert ("db-branch", "0.8.0", "amd64") in by_key, "older core version must stay"
assert ("db-branch", "0.8.1", "amd64") in by_key, "new core version must be added"
assert ("db-branch-auth", "0.1.14", "amd64") in by_key, "auth must stay"
assert by_key[("db-branch-auth", "0.1.14", "amd64")].sha256 == "auth14new", "duplicate (pkg, ver, arch) must be deduplicated in favor of new"
assert len([s for s in stanzas if s.package == "db-branch-auth" and s.version == "0.1.14"]) == 1
assert all(s.package != "db-branch-anon" for s in stanzas), "discontinued package must be dropped"
assert " second line" in by_key[("db-branch", "0.8.0", "amd64")].raw, "multiline description preserved"

# Incomplete stanzas (missing Architecture, Filename, or SHA256) must be rejected.
for bad in [
    "Package: broken\nVersion: 1.0.0\nFilename: f\nSHA256: s\n\n",
    "Package: broken\nVersion: 1.0.0\nArchitecture: amd64\nSHA256: s\n\n",
    "Package: broken\nVersion: 1.0.0\nArchitecture: amd64\nFilename: f\n\n",
]:
    try:
        mod.parse_stanzas(bad)
    except ValueError:
        pass
    else:
        raise AssertionError(f"incomplete stanza accepted: {bad!r}")
`
	out, err := exec.Command("python3", "-B", "-c", py).CombinedOutput()
	if err != nil {
		t.Fatalf("python3 failed: %v\n%s", err, out)
	}
}

func TestPublishApt_検証失敗時のリトライと一時エラー回復と上限到達失敗(t *testing.T) {
	py := `
import gzip, hashlib, importlib.util, json, os, pathlib, random, tempfile, time

spec = importlib.util.spec_from_file_location("publish_apt", pathlib.Path("publish-apt.py"))
mod = importlib.util.module_from_spec(spec)
spec.loader.exec_module(mod)

def fake_build_and_sign(repo_dir, key, passphrase=None):
    dists = os.path.join(repo_dir, "dists", "stable")
    lines = ["Origin: db-branch", "Suite: stable", "Codename: stable", "SHA256:"]
    for arch in ("amd64", "arm64"):
        for suffix in ("", ".gz"):
            rel = f"main/binary-{arch}/Packages{suffix}"
            data = open(os.path.join(dists, rel), "rb").read()
            lines.append(f" {hashlib.sha256(data).hexdigest()} {len(data):16d} {rel}")
    rel_bytes = ("\n".join(lines) + "\n").encode("utf-8")
    open(os.path.join(dists, "Release"), "wb").write(rel_bytes)
    open(os.path.join(dists, "Release.gpg"), "wb").write(b"fake-sig")
    inrel = b"-----BEGIN PGP SIGNED MESSAGE-----\nHash: SHA256\n\n" + rel_bytes + b"-----BEGIN PGP SIGNATURE-----\nfake\n-----END PGP SIGNATURE-----\n"
    open(os.path.join(dists, "InRelease"), "wb").write(inrel)

def seed_repo(repo_dir, pkg, ver, sha):
    for arch in ("amd64", "arm64"):
        pdir = os.path.join(repo_dir, f"dists/stable/main/binary-{arch}")
        os.makedirs(pdir, exist_ok=True)
        st = f"Package: {pkg}\nVersion: {ver}\nArchitecture: {arch}\nFilename: pool/main/d/{pkg}/{pkg}_{ver}_{arch}.deb\nSHA256: {sha}\n"
        open(os.path.join(pdir, "Packages"), "w").write(st)
    os.makedirs(os.path.join(repo_dir, f"pool/main/d/{pkg}"), exist_ok=True)
    for arch in ("amd64", "arm64"):
        open(os.path.join(repo_dir, f"pool/main/d/{pkg}/{pkg}_{ver}_{arch}.deb"), "wb").write(b"deb")

def seed_origin(store_dir):
    with tempfile.TemporaryDirectory() as tmp:
        seed_repo(tmp, "db-branch", "0.8.0", "sha800")
        st = mod.LocalDirStorage(store_dir)
        mod.publish_repo(tmp, st, "KEY", retry_base_delay=0, retry_max_delay=0, settle_seconds=0,
                         lease_confirm_seconds=0, build_and_sign=fake_build_and_sign, gpg_verify=lambda a, b, c: None)

# 1. Retry succeeds when first 2 writes are overwritten, and repo_dir is NOT mutated in-place.
with tempfile.TemporaryDirectory() as td:
    store_dir = os.path.join(td, "store")
    repo_dir = os.path.join(td, "repo")
    seed_origin(store_dir)
    seed_repo(repo_dir, "db-branch-auth", "0.1.15", "sha115")
    orig_amd64 = open(os.path.join(repo_dir, "dists/stable/main/binary-amd64/Packages")).read()

    inrel_writes = [0]
    def clobber_twice(op, rel, data):
        if op == "put" and rel == "dists/stable/InRelease":
            inrel_writes[0] += 1
            if inrel_writes[0] <= 2:
                p = os.path.join(store_dir, "dists/stable/main/binary-amd64/Packages")
                stale = "Package: db-branch\nVersion: 0.7.0\nArchitecture: amd64\nFilename: pool/main/d/db-branch/db-branch_0.7.0_amd64.deb\nSHA256: sha700\n"
                open(p, "w").write(stale)
                open(p + ".gz", "wb").write(gzip.compress(stale.encode(), mtime=0))

    st = mod.LocalDirStorage(store_dir, hook=clobber_twice)
    res = mod.publish_repo(repo_dir, st, "KEY", max_attempts=5, retry_base_delay=0, retry_max_delay=0,
                           settle_seconds=0, lease_confirm_seconds=0, build_and_sign=fake_build_and_sign, gpg_verify=lambda a, b, c: None)
    assert res["attempts"] == 3, f"expected success on 3rd attempt, got {res}"
    assert open(os.path.join(repo_dir, "dists/stable/main/binary-amd64/Packages")).read() == orig_amd64, "repo_dir must not be mutated in-place"

# 2. Pre-upload freshness check aborts before writing if origin changes mid-merge.
with tempfile.TemporaryDirectory() as td:
    store_dir = os.path.join(td, "store")
    repo_dir = os.path.join(td, "repo")
    seed_origin(store_dir)
    seed_repo(repo_dir, "db-branch-auth", "0.1.15", "sha115")

    injected = [False]
    put_events = []
    def inject_mid_merge(op, rel, data):
        if op == "put" and rel.startswith("dists/"):
            put_events.append((op, rel))
    st = mod.LocalDirStorage(store_dir, hook=inject_mid_merge)

    def sign_and_mutate_origin(rdir, key, pp=None):
        fake_build_and_sign(rdir, key, pp)
        if not injected[0]:
            injected[0] = True
            p = os.path.join(store_dir, "dists/stable/main/binary-amd64/Packages")
            extra = open(p).read() + "\nPackage: db-branch\nVersion: 0.8.1\nArchitecture: amd64\nFilename: pool/main/d/db-branch/db-branch_0.8.1_amd64.deb\nSHA256: sha801\n"
            open(p, "w").write(extra)

    res = mod.publish_repo(repo_dir, st, "KEY", max_attempts=5, retry_base_delay=0, retry_max_delay=0,
                           settle_seconds=0, lease_confirm_seconds=0, build_and_sign=sign_and_mutate_origin, gpg_verify=lambda a, b, c: None)
    assert res["attempts"] == 2, f"expected attempt 1 to abort pre-upload and attempt 2 to succeed, got {res}"
    assert len([x for x in put_events if x[1] == "dists/stable/InRelease"]) == 1

# 3. Transient RuntimeError during upload is retried and lease is released cleanly.
with tempfile.TemporaryDirectory() as td:
    store_dir = os.path.join(td, "store")
    repo_dir = os.path.join(td, "repo")
    seed_origin(store_dir)
    seed_repo(repo_dir, "db-branch-auth", "0.1.15", "sha115")

    fail_once = [True]
    def transient_put_err(op, rel, data):
        if op == "put" and rel == "dists/stable/Release" and fail_once[0]:
            fail_once[0] = False
            raise RuntimeError("503 Service Unavailable")
    st = mod.LocalDirStorage(store_dir, hook=transient_put_err)
    res = mod.publish_repo(repo_dir, st, "KEY", max_attempts=5, retry_base_delay=0, retry_max_delay=0,
                           settle_seconds=0, lease_confirm_seconds=0, build_and_sign=fake_build_and_sign, gpg_verify=lambda a, b, c: None)
    assert res["attempts"] == 2
    assert st.get(mod.LOCK_KEY) is None, "lease must be released after success"

# 4. Expired lease is safely reclaimed.
with tempfile.TemporaryDirectory() as td:
    store_dir = os.path.join(td, "store")
    repo_dir = os.path.join(td, "repo")
    seed_origin(store_dir)
    seed_repo(repo_dir, "db-branch-auth", "0.1.15", "sha115")
    st = mod.LocalDirStorage(store_dir)
    st.put(mod.LOCK_KEY, json.dumps({"owner": "dead-worker", "expires_at": time.time() - 60}).encode(), "no-store")
    res = mod.publish_repo(repo_dir, st, "KEY", max_attempts=3, retry_base_delay=0, retry_max_delay=0,
                           settle_seconds=0, lease_confirm_seconds=0, build_and_sign=fake_build_and_sign, gpg_verify=lambda a, b, c: None)
    assert res["attempts"] == 1
    assert st.get(mod.LOCK_KEY) is None

# 5. Exceeding max_attempts fails loudly and releases lease.
with tempfile.TemporaryDirectory() as td:
    store_dir = os.path.join(td, "store")
    repo_dir = os.path.join(td, "repo")
    seed_origin(store_dir)
    seed_repo(repo_dir, "db-branch-auth", "0.1.15", "sha115")

    def always_clobber(op, rel, data):
        if op == "put" and rel == "dists/stable/InRelease":
            p = os.path.join(store_dir, "dists/stable/main/binary-amd64/Packages")
            open(p, "w").write("Package: db-branch\nVersion: 0.8.0\nArchitecture: amd64\nFilename: f\nSHA256: s\n")

    st = mod.LocalDirStorage(store_dir, hook=always_clobber)
    try:
        mod.publish_repo(repo_dir, st, "KEY", max_attempts=5, retry_base_delay=0, retry_max_delay=0,
                         settle_seconds=0, lease_confirm_seconds=0, build_and_sign=fake_build_and_sign, gpg_verify=lambda a, b, c: None)
    except RuntimeError as exc:
        assert "5 attempts" in str(exc)
    else:
        raise AssertionError("expected RuntimeError when max_attempts exceeded")
    assert st.get(mod.LOCK_KEY) is None, "lease must be released even on failure"

# 6. Backoff jitter stays non-degenerate even for attempt >= 3.
sleeps = []
orig_sleep = mod.time.sleep
try:
    mod.time.sleep = lambda s: sleeps.append(s)
    rng = random.Random(123)
    for attempt in (1, 2, 3, 4, 5):
        mod._sleep_backoff(15.0, 35.0, attempt, rng)
    assert len(set(sleeps[2:])) > 1, f"jitter collapsed on late attempts: {sleeps}"
    assert all(7.5 <= s <= 35.0 for s in sleeps), f"sleep out of expected bounds: {sleeps}"
finally:
    mod.time.sleep = orig_sleep

# 7. R2Storage get/put/delete/pool_size error handling & CLI safety guards.
class FakeProc:
    def __init__(self, rc, stdout="", stderr=""):
        self.returncode = rc
        self.stdout = stdout
        self.stderr = stderr

orig_run = mod.subprocess.run
try:
    r2 = mod.R2Storage("db-branch-apt", "", "https://apt.db-branch.com")
    r2._ready = True
    mod.subprocess.run = lambda *a, **kw: FakeProc(1, stderr="ERROR: The specified key does not exist.")
    assert r2.get("dists/stable/main/binary-amd64/Packages") is None

    mod.subprocess.run = lambda *a, **kw: FakeProc(1, stderr="ERROR: 403 Forbidden: invalid API token")
    for fn in (
        lambda: r2.get("dists/stable/main/binary-amd64/Packages"),
        lambda: r2.put("dists/stable/Release", b"x", "public, max-age=60"),
        lambda: r2.delete("dists/stable/Release"),
    ):
        try:
            fn()
        except RuntimeError as exc:
            assert "403 Forbidden" in str(exc)
        else:
            raise AssertionError("R2 failure must raise RuntimeError")

    mod.subprocess.run = lambda *a, **kw: FakeProc(0, stdout="HTTP/2 200\r\nContent-Length: 42\r\n\r\n")
    assert r2.pool_size("pool/main/d/db-branch/a.deb") == 42
    mod.subprocess.run = lambda *a, **kw: FakeProc(0, stdout="HTTP/2 404\r\n\r\n")
    assert r2.pool_size("pool/main/d/db-branch/a.deb") == -1
finally:
    mod.subprocess.run = orig_run

# CLI guards: missing --key and --delete without --confirm-delete on root prefix.
for bad_args, want in [
    ([tempfile.gettempdir()], "missing --key"),
    ([tempfile.gettempdir(), "--delete"], "confirm-delete"),
]:
    try:
        mod.main(bad_args)
    except SystemExit as exc:
        assert want in str(exc), f"unexpected exit msg: {exc}"
    else:
        raise AssertionError(f"expected SystemExit for {bad_args}")
`
	out, err := exec.Command("python3", "-B", "-c", py).CombinedOutput()
	if err != nil {
		t.Fatalf("python3 failed: %v\n%s", err, out)
	}
}

func TestPublishApt_GPG署名鍵ピン留めと改ざん検証をテストする(t *testing.T) {
	if _, err := exec.LookPath("gpg"); err != nil {
		t.Skip("gpg not installed")
	}
	py := `
import gzip, hashlib, importlib.util, os, pathlib, subprocess, tempfile

spec = importlib.util.spec_from_file_location("publish_apt", pathlib.Path("publish-apt.py"))
mod = importlib.util.module_from_spec(spec)
spec.loader.exec_module(mod)

with tempfile.TemporaryDirectory(prefix="apt-gpg-") as td:
    gh = os.path.join(td, "gnupg")
    os.makedirs(gh, mode=0o700)
    orig_gh = os.environ.get("GNUPGHOME")
    os.environ["GNUPGHOME"] = gh
    try:
        for uid in ("Key A <a@example.invalid>", "Key B <b@example.invalid>"):
            subprocess.run(["gpg", "--batch", "--passphrase", "", "--quick-generate-key", uid, "default", "default", "never"],
                           check=True, capture_output=True)
        fprs = [l.split(":")[9] for l in subprocess.check_output(["gpg", "--list-secret-keys", "--with-colons"], text=True).splitlines() if l.startswith("fpr:")]
        fpr_a, fpr_b = fprs[0], fprs[1]

        rel_bytes = b"Origin: db-branch\nSuite: stable\nCodename: stable\nSHA256:\n"
        pkg_bytes = b"Package: db-branch\nVersion: 0.8.1\nArchitecture: amd64\nFilename: pool/main/d/db-branch/db-branch_0.8.1_amd64.deb\nSHA256: abc\n"
        gz_bytes = gzip.compress(pkg_bytes, mtime=0)
        rel_bytes += f" {hashlib.sha256(pkg_bytes).hexdigest()} {len(pkg_bytes):16d} main/binary-amd64/Packages\n".encode()
        rel_bytes += f" {hashlib.sha256(gz_bytes).hexdigest()} {len(gz_bytes):16d} main/binary-amd64/Packages.gz\n".encode()
        rel_bytes += f" {hashlib.sha256(b'').hexdigest()} {0:16d} main/binary-arm64/Packages\n".encode()
        gz_empty = gzip.compress(b"", mtime=0)
        rel_bytes += f" {hashlib.sha256(gz_empty).hexdigest()} {len(gz_empty):16d} main/binary-arm64/Packages.gz\n".encode()

        rel_p = os.path.join(td, "Release")
        gpg_p = os.path.join(td, "Release.gpg")
        in_p = os.path.join(td, "InRelease")
        open(rel_p, "wb").write(rel_bytes)
        mod._run_gpg(fpr_a, None, ["--clearsign", "-o", in_p, rel_p])
        mod._run_gpg(fpr_a, None, ["--armor", "--detach-sign", "-o", gpg_p, rel_p])

        fetched = {
            "dists/stable/Release": rel_bytes,
            "dists/stable/Release.gpg": open(gpg_p, "rb").read(),
            "dists/stable/InRelease": open(in_p, "rb").read(),
            "dists/stable/main/binary-amd64/Packages": pkg_bytes,
            "dists/stable/main/binary-amd64/Packages.gz": gz_bytes,
            "dists/stable/main/binary-arm64/Packages": b"",
            "dists/stable/main/binary-arm64/Packages.gz": gz_empty,
        }
        want_stanzas = {"amd64": mod.parse_stanzas(pkg_bytes.decode()), "arm64": []}

        # 1. Valid signature by Key A passes verifier for Key A.
        assert mod.verify_origin_state(fetched, want_stanzas, {"amd64": {}, "arm64": {}}, set(), mod.make_gpg_verifier(fpr_a)) == []

        # 2. Signature by Key A MUST be rejected when verifier expects Key B!
        errs_wrong_key = mod.verify_origin_state(fetched, want_stanzas, {"amd64": {}, "arm64": {}}, set(), mod.make_gpg_verifier(fpr_b))
        assert any("signature verification failed" in e for e in errs_wrong_key), errs_wrong_key

        # 3. Corrupted Packages.gz must be rejected.
        bad_gz = dict(fetched)
        bad_gz["dists/stable/main/binary-amd64/Packages.gz"] = b"not-gzip"
        errs_gz = mod.verify_origin_state(bad_gz, want_stanzas, {"amd64": {}, "arm64": {}}, set(), mod.make_gpg_verifier(fpr_a))
        assert any("corrupt" in e for e in errs_gz), errs_gz

        # 4. Tampered InRelease body must be rejected.
        bad_inrel = dict(fetched)
        bad_inrel["dists/stable/InRelease"] = fetched["dists/stable/InRelease"].replace(b"Origin: db-branch", b"Origin: evil")
        errs_tamper = mod.verify_origin_state(bad_inrel, want_stanzas, {"amd64": {}, "arm64": {}}, set(), mod.make_gpg_verifier(fpr_a))
        assert any("does not match Release" in e or "signature verification failed" in e for e in errs_tamper), errs_tamper
    finally:
        if orig_gh is None:
            os.environ.pop("GNUPGHOME", None)
        else:
            os.environ["GNUPGHOME"] = orig_gh
`
	out, err := exec.Command("python3", "-B", "-c", py).CombinedOutput()
	if err != nil {
		t.Fatalf("python3 failed: %v\n%s", err, out)
	}
}

func TestPublishApt_並行公開の競合再現で従来方式は消え修正版は両方残る(t *testing.T) {
	py := `
import hashlib, importlib.util, os, pathlib, random, tempfile, threading, time

spec = importlib.util.spec_from_file_location("publish_apt", pathlib.Path("publish-apt.py"))
mod = importlib.util.module_from_spec(spec)
spec.loader.exec_module(mod)

def fake_build_and_sign(repo_dir, key, passphrase=None):
    dists = os.path.join(repo_dir, "dists", "stable")
    lines = ["Origin: db-branch", "Suite: stable", "Codename: stable", "SHA256:"]
    for arch in ("amd64", "arm64"):
        for suffix in ("", ".gz"):
            rel = f"main/binary-{arch}/Packages{suffix}"
            data = open(os.path.join(dists, rel), "rb").read()
            lines.append(f" {hashlib.sha256(data).hexdigest()} {len(data):16d} {rel}")
    rel_bytes = ("\n".join(lines) + "\n").encode("utf-8")
    open(os.path.join(dists, "Release"), "wb").write(rel_bytes)
    open(os.path.join(dists, "Release.gpg"), "wb").write(b"fake-sig")
    inrel = b"-----BEGIN PGP SIGNED MESSAGE-----\nHash: SHA256\n\n" + rel_bytes + b"-----BEGIN PGP SIGNATURE-----\nfake\n-----END PGP SIGNATURE-----\n"
    open(os.path.join(dists, "InRelease"), "wb").write(inrel)

def seed_repo(repo_dir, pkg, ver, sha):
    for arch in ("amd64", "arm64"):
        pdir = os.path.join(repo_dir, f"dists/stable/main/binary-{arch}")
        os.makedirs(pdir, exist_ok=True)
        st = f"Package: {pkg}\nVersion: {ver}\nArchitecture: {arch}\nFilename: pool/main/d/{pkg}/{pkg}_{ver}_{arch}.deb\nSHA256: {sha}\n"
        open(os.path.join(pdir, "Packages"), "w").write(st)
    os.makedirs(os.path.join(repo_dir, f"pool/main/d/{pkg}"), exist_ok=True)
    for arch in ("amd64", "arm64"):
        open(os.path.join(repo_dir, f"pool/main/d/{pkg}/{pkg}_{ver}_{arch}.deb"), "wb").write(b"deb")

def seed_initial_store(store_dir):
    for name, ver, sha in [("db-branch", "0.8.0", "sha800"), ("db-branch-auth", "0.1.14", "sha114")]:
        with tempfile.TemporaryDirectory() as tmp:
            seed_repo(tmp, name, ver, sha)
            mod.publish_repo(tmp, mod.LocalDirStorage(store_dir), "KEY", retry_base_delay=0, retry_max_delay=0,
                             settle_seconds=0, lease_confirm_seconds=0, build_and_sign=fake_build_and_sign, gpg_verify=lambda a, b, c: None)

# Part 1: Reproduce the 2026-12-17 race using the old "read once, sleep/build, blind overwrite" pattern.
with tempfile.TemporaryDirectory() as td:
    store_dir = os.path.join(td, "old_store")
    seed_initial_store(store_dir)
    barrier = threading.Barrier(2)

    def old_blind_publish(pkg, ver, sha, write_delay):
        st = mod.LocalDirStorage(store_dir)
        pre = {arch: st.get(f"dists/stable/main/binary-{arch}/Packages").decode() for arch in ("amd64", "arm64")}
        barrier.wait(timeout=5)
        time.sleep(write_delay)
        for arch in ("amd64", "arm64"):
            new_st = f"Package: {pkg}\nVersion: {ver}\nArchitecture: {arch}\nFilename: pool/main/d/{pkg}/{pkg}_{ver}_{arch}.deb\nSHA256: {sha}\n"
            merged = mod.merge_packages(pre[arch], new_st)
            st.put(f"dists/stable/main/binary-{arch}/Packages", merged.encode(), "public, max-age=60")

    t1 = threading.Thread(target=old_blind_publish, args=("db-branch", "0.8.1", "sha801", 0.0))
    t2 = threading.Thread(target=old_blind_publish, args=("db-branch-auth", "0.1.15", "sha115", 0.05))
    t1.start(); t2.start(); t1.join(); t2.join()

    amd64 = mod.parse_stanzas(mod.LocalDirStorage(store_dir).get("dists/stable/main/binary-amd64/Packages").decode())
    keys = {(s.package, s.version) for s in amd64}
    assert ("db-branch", "0.8.1") not in keys and ("db-branch-auth", "0.1.15") in keys, f"expected old race to drop 0.8.1, got {keys}"

# Part 2: Concurrent publish WITH lease serialization even when second worker has huge upload delay (> settle_seconds).
with tempfile.TemporaryDirectory() as td:
    store_dir = os.path.join(td, "lease_store")
    seed_initial_store(store_dir)
    repo_core = os.path.join(td, "core")
    repo_mod = os.path.join(td, "mod")
    seed_repo(repo_core, "db-branch", "0.8.1", "sha801")
    seed_repo(repo_mod, "db-branch-auth", "0.1.15", "sha115")

    start_barrier = threading.Barrier(2)
    errors = []

    def run_lease_worker(tag, rdir, extra_upload_delay):
        try:
            def hook(op, rel, data):
                if op == "put" and rel == "dists/stable/main/binary-amd64/Packages":
                    time.sleep(extra_upload_delay)
            start_barrier.wait(timeout=5)
            st = mod.LocalDirStorage(store_dir, hook=hook)
            mod.publish_repo(
                rdir, st, "KEY",
                max_attempts=5, retry_base_delay=0.05, retry_max_delay=0.12,
                settle_seconds=0.05, lease_ttl_seconds=30.0, lease_confirm_seconds=0.03,
                build_and_sign=fake_build_and_sign, gpg_verify=lambda a, b, c: None,
                rng=random.Random(42 if tag == "core" else 99),
            )
        except Exception as exc:
            errors.append((tag, repr(exc)))

    t1 = threading.Thread(target=run_lease_worker, args=("core", repo_core, 0.0))
    t2 = threading.Thread(target=run_lease_worker, args=("mod", repo_mod, 0.25))
    t1.start(); t2.start(); t1.join(); t2.join()
    assert not errors, f"leased concurrent publish failed: {errors}"

    final_store = mod.LocalDirStorage(store_dir)
    for arch in ("amd64", "arm64"):
        stanzas = mod.parse_stanzas(final_store.get(f"dists/stable/main/binary-{arch}/Packages").decode())
        keys = {(s.package, s.version) for s in stanzas}
        for want in [("db-branch", "0.8.0"), ("db-branch", "0.8.1"), ("db-branch-auth", "0.1.14"), ("db-branch-auth", "0.1.15")]:
            assert want in keys, f"{arch}: missing {want} in final store: {keys}"
    fetched = mod._fetch_origin_index_files(final_store)
    assert not mod.verify_origin_state(fetched, {}, {}, set(), lambda a, b, c: None)

# Part 3: Concurrent publish WITHOUT lease (optimistic fallback layer) also converges with both packages intact.
with tempfile.TemporaryDirectory() as td:
    store_dir = os.path.join(td, "opt_store")
    seed_initial_store(store_dir)
    repo_core = os.path.join(td, "core")
    repo_mod = os.path.join(td, "mod")
    seed_repo(repo_core, "db-branch", "0.8.1", "sha801")
    seed_repo(repo_mod, "db-branch-auth", "0.1.15", "sha115")

    read_barrier = threading.Barrier(2)
    first_round = {"core": True, "mod": True}
    errors = []

    def run_opt_worker(tag, rdir, extra_upload_delay):
        try:
            def hook(op, rel, data):
                if first_round[tag] and op == "put" and rel == "dists/stable/main/binary-amd64/Packages":
                    time.sleep(extra_upload_delay)
            def build_fn(rd, key, pp=None):
                fake_build_and_sign(rd, key, pp)
                if first_round[tag]:
                    first_round[tag] = False
                    read_barrier.wait(timeout=5)
            st = mod.LocalDirStorage(store_dir, hook=hook)
            mod.publish_repo(
                rdir, st, "KEY",
                max_attempts=5, retry_base_delay=0.05, retry_max_delay=0.1,
                settle_seconds=0.15, lease_ttl_seconds=0, lease_confirm_seconds=0,
                build_and_sign=build_fn, gpg_verify=lambda a, b, c: None,
                rng=random.Random(42 if tag == "core" else 99),
            )
        except Exception as exc:
            errors.append((tag, repr(exc)))

    t1 = threading.Thread(target=run_opt_worker, args=("core", repo_core, 0.0))
    t2 = threading.Thread(target=run_opt_worker, args=("mod", repo_mod, 0.05))
    t1.start(); t2.start(); t1.join(); t2.join()
    assert not errors, f"optimistic concurrent publish failed: {errors}"

    final_store = mod.LocalDirStorage(store_dir)
    for arch in ("amd64", "arm64"):
        stanzas = mod.parse_stanzas(final_store.get(f"dists/stable/main/binary-{arch}/Packages").decode())
        keys = {(s.package, s.version) for s in stanzas}
        for want in [("db-branch", "0.8.0"), ("db-branch", "0.8.1"), ("db-branch-auth", "0.1.14"), ("db-branch-auth", "0.1.15")]:
            assert want in keys, f"{arch}: missing {want} in final store: {keys}"
    fetched = mod._fetch_origin_index_files(final_store)
    assert not mod.verify_origin_state(fetched, {}, {}, set(), lambda a, b, c: None)
`
	out, err := exec.Command("python3", "-B", "-c", py).CombinedOutput()
	if err != nil {
		t.Fatalf("python3 failed: %v\n%s", err, out)
	}
}

func TestPublishApt_実GPGとaptFtpArchiveとaptGetで並行公開のE2Eを検証する(t *testing.T) {
	for _, tool := range []string{"python3", "dpkg-deb", "apt-ftparchive", "gpg", "apt-get", "apt-cache"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s not installed: skipping real APT E2E", tool)
		}
	}
	py := `
import os, shutil, subprocess, tempfile

def make_deb(out_dir, pkg, ver, arch):
    root = tempfile.mkdtemp(prefix="deb-root-")
    try:
        deb_inf = os.path.join(root, "DEBIAN")
        os.makedirs(deb_inf, exist_ok=True)
        open(os.path.join(deb_inf, "control"), "w").write(
            f"Package: {pkg}\nVersion: {ver}\nArchitecture: {arch}\nMaintainer: Test <test@example.invalid>\nDescription: test pkg\n"
        )
        os.makedirs(os.path.join(root, "usr/share/doc", pkg), exist_ok=True)
        open(os.path.join(root, "usr/share/doc", pkg, "README"), "w").write(f"{pkg} {ver}\n")
        deb_path = os.path.join(out_dir, f"{pkg}_{ver}_{arch}.deb")
        subprocess.run(["dpkg-deb", "--build", root, deb_path], check=True, stdout=subprocess.DEVNULL)
        return deb_path
    finally:
        shutil.rmtree(root, ignore_errors=True)

with tempfile.TemporaryDirectory(prefix="apt-e2e-") as td:
    gnupghome = os.path.join(td, "gnupg")
    os.makedirs(gnupghome, mode=0o700)
    env = dict(os.environ, GNUPGHOME=gnupghome, GPG_PASSPHRASE="test-passphrase")
    subprocess.run(
        ["gpg", "--batch", "--passphrase", "test-passphrase", "--quick-generate-key",
         "db-branch test <test@example.invalid>", "default", "default", "never"],
        env=env, check=True, capture_output=True,
    )
    out = subprocess.check_output(["gpg", "--list-secret-keys", "--with-colons"], env=env, text=True)
    fpr = next(line.split(":")[9] for line in out.splitlines() if line.startswith("fpr:"))

    store_dir = os.path.join(td, "store")
    os.makedirs(store_dir)
    disc_file = os.path.join(td, "discontinued")
    open(disc_file, "w").write("db-branch-anon\n")

    def build_stage(name, specs):
        stage = os.path.join(td, f"stage-{name}")
        debs_dir = os.path.join(td, f"debs-{name}")
        os.makedirs(debs_dir)
        debs = [make_deb(debs_dir, pkg, ver, arch) for pkg, ver, arch in specs]
        apt_repo_sh = "./apt-repo.sh" if os.path.exists("./apt-repo.sh") else "../../db-branch/scripts/apt-repo.sh"
        subprocess.run(["sh", apt_repo_sh, stage, fpr, *debs], env=env, check=True, capture_output=True)
        return stage

    seed_stage = build_stage("seed", [
        ("db-branch", "0.8.0", "amd64"), ("db-branch", "0.8.0", "arm64"),
        ("db-branch-auth", "0.1.14", "amd64"), ("db-branch-auth", "0.1.14", "arm64"),
    ])
    subprocess.run([
        "python3", "publish-apt.py", seed_stage,
        "--key", fpr, "--discontinued", disc_file, "--local-store", store_dir,
        "--retry-base-delay", "0.05", "--retry-max-delay", "0.1", "--settle-seconds", "0", "--lease-confirm-seconds", "0",
    ], env=env, check=True, capture_output=True)

    core_stage = build_stage("core", [("db-branch", "0.8.1", "amd64"), ("db-branch", "0.8.1", "arm64")])
    mod_stage = build_stage("mod", [("db-branch-auth", "0.1.15", "amd64"), ("db-branch-auth", "0.1.15", "arm64")])

    p1 = subprocess.Popen([
        "python3", "publish-apt.py", core_stage,
        "--key", fpr, "--discontinued", disc_file, "--local-store", store_dir,
        "--retry-base-delay", "0.1", "--retry-max-delay", "0.3", "--settle-seconds", "0.2", "--lease-confirm-seconds", "0.05",
    ], env=env, stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True)
    p2 = subprocess.Popen([
        "python3", "publish-apt.py", mod_stage,
        "--key", fpr, "--discontinued", disc_file, "--local-store", store_dir,
        "--retry-base-delay", "0.1", "--retry-max-delay", "0.3", "--settle-seconds", "0.2", "--lease-confirm-seconds", "0.05",
    ], env=env, stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True)
    out1, err1 = p1.communicate(timeout=60)
    out2, err2 = p2.communicate(timeout=60)
    assert p1.returncode == 0, f"core publish failed: {out1}\n{err1}"
    assert p2.returncode == 0, f"mod publish failed: {out2}\n{err2}"

    apt_dir = os.path.join(td, "apt-client")
    for sub in ("state/lists/partial", "cache/archives/partial",
                "etc/apt.conf.d", "etc/preferences.d", "etc/sources.list.d", "etc/auth.conf.d"):
        os.makedirs(os.path.join(apt_dir, sub), exist_ok=True)
    status_file = os.path.join(apt_dir, "state/status")
    apt_conf = os.path.join(apt_dir, "etc/apt.conf")
    prefs_file = os.path.join(apt_dir, "etc/preferences")
    netrc_file = os.path.join(apt_dir, "etc/auth.conf")
    for empty_f in (status_file, prefs_file, netrc_file):
        with open(empty_f, "w"):
            pass
    with open(apt_conf, "w") as f:
        f.write(
            f'Dir::Etc "{apt_dir}/etc";\n'
            f'Dir::Etc::parts "{apt_dir}/etc/apt.conf.d";\n'
            f'Dir::Etc::preferences "{prefs_file}";\n'
            f'Dir::Etc::preferencesparts "{apt_dir}/etc/preferences.d";\n'
        )
    slist = os.path.join(apt_dir, "etc/sources.list")
    key_gpg = os.path.join(store_dir, "db-branch.gpg")
    with open(slist, "w") as f:
        f.write(f"deb [signed-by={key_gpg}] file://{store_dir} stable main\n")
    opts = [
        "-o", f"Dir::Etc={apt_dir}/etc",
        "-o", f"Dir::Etc::sourcelist={slist}",
        "-o", f"Dir::Etc::sourceparts={apt_dir}/etc/sources.list.d",
        "-o", f"Dir::Etc::main={apt_conf}",
        "-o", f"Dir::Etc::parts={apt_dir}/etc/apt.conf.d",
        "-o", f"Dir::Etc::preferences={prefs_file}",
        "-o", f"Dir::Etc::preferencesparts={apt_dir}/etc/preferences.d",
        "-o", f"Dir::Etc::netrc={netrc_file}",
        "-o", f"Dir::Etc::netrcparts={apt_dir}/etc/auth.conf.d",
        "-o", f"Dir::State={apt_dir}/state",
        "-o", f"Dir::State::lists={apt_dir}/state/lists",
        "-o", f"Dir::State::status={status_file}",
        "-o", f"Dir::Cache={apt_dir}/cache",
        "-o", "APT::Sandbox::User=",
    ]
    apt_env = dict(os.environ, APT_CONFIG=apt_conf)
    subprocess.run(["apt-get", *opts, "update"], env=apt_env, check=True, capture_output=True)
    for pkg, want_ver in [("db-branch", "0.8.1"), ("db-branch-auth", "0.1.15")]:
        pol = subprocess.check_output(["apt-cache", *opts, "policy", pkg], env=apt_env, text=True)
        assert f"Candidate: {want_ver}" in pol, f"{pkg} policy unexpected:\n{pol}"
        assert "0.8.0" in pol or "0.1.14" in pol, f"older version missing from {pkg} policy:\n{pol}"
    subprocess.run(["apt-get", *opts, "download", "db-branch=0.8.1", "db-branch-auth=0.1.15"], env=apt_env, cwd=apt_dir, check=True, capture_output=True)
`
	out, err := exec.Command("python3", "-B", "-c", py).CombinedOutput()
	if err != nil {
		t.Fatalf("python3 failed: %v\n%s", err, out)
	}
}
