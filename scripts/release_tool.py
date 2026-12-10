#!/usr/bin/env python3
"""Deterministic release packaging and readiness verification for WrongEndpoint.

scripts/release.sh and scripts/verify-release-readiness.sh call this helper; it
uses only the Python standard library. Subcommands:

  archive      write a reproducible tar.gz or zip of one directory
  oci-merge    combine single-platform OCI layouts into one multi-platform layout
  tree-hash    print a digest of a directory tree (paths, modes and contents)
  sdk-stage    copy the built TypeScript SDK and stamp the release version
  manifest     write release-manifest.json and SHA256SUMS for a release directory
  decision     write an unsigned readiness decision for a release directory
  verify       check a signed decision against a release directory
  fixture      write a synthetic release directory for the verifier self-test
"""

import argparse
import gzip
import hashlib
import io
import json
import os
import re
import shutil
import stat
import subprocess
import sys
import tarfile
import tempfile
import zipfile

MANIFEST = "release-manifest.json"
SUMS = "SHA256SUMS"
MANIFEST_SCHEMA = "wrongendpoint.release-manifest/v1"
DECISION_SCHEMA = "wrongendpoint.release-readiness/v1"
TARGETS = ["linux/amd64", "linux/arm64", "darwin/amd64", "darwin/arm64", "windows/amd64"]
IMAGE_PLATFORMS = ["linux/amd64", "linux/arm64"]
VERSION_RE = re.compile(r"^v[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.-]+)?$")
REVISION_RE = re.compile(r"^[0-9a-f]{40}$")
SHA_RE = re.compile(r"^[0-9a-f]{64}$")
NAME_RE = re.compile(r"^[A-Za-z0-9@._+-]+$")
LDFLAGS = "-s -w -X github.com/apet97/wrongendpoint/internal/config.Version={version}"
SERVER, CLI = "wrongendpoint-server", "wrongendpoint"
NOTICES = ["LICENSE", "NOTICE", "THIRD_PARTY_NOTICES.md"]
PROVIDER = "terraform-provider-wrongendpoint"
OCI_INDEX = "application/vnd.oci.image.index.v1+json"
OCI_MANIFEST = "application/vnd.oci.image.manifest.v1+json"
OCI_CONFIG = "application/vnd.oci.image.config.v1+json"
OCI_LAYER = "application/vnd.oci.image.layer.v1.tar+gzip"
MAX_MEMBER = 2 << 30


class Denied(Exception):
    pass


def canonical(obj):
    return (json.dumps(obj, sort_keys=True, separators=(",", ":"), ensure_ascii=True)).encode()


def pretty(obj):
    return (json.dumps(obj, sort_keys=True, indent=2, ensure_ascii=True) + "\n").encode()


def sha256_bytes(data):
    return hashlib.sha256(data).hexdigest()


def sha256_file(path):
    h = hashlib.sha256()
    with open(path, "rb") as f:
        for chunk in iter(lambda: f.read(1 << 20), b""):
            h.update(chunk)
    return h.hexdigest()


def write_bytes(path, data):
    with open(path, "wb") as f:
        f.write(data)


def walk(root):
    """Sorted (relative path, absolute path, is_dir) entries below root, without symlinks."""
    out = []
    for dirpath, dirnames, filenames in os.walk(root):
        dirnames.sort()
        for name in dirnames + filenames:
            full = os.path.join(dirpath, name)
            if os.path.islink(full):
                raise SystemExit(f"refusing to package symbolic link {full}")
            out.append((os.path.relpath(full, root).replace(os.sep, "/"), full, os.path.isdir(full)))
    out.sort()
    return out


def file_mode(path):
    return 0o755 if os.stat(path).st_mode & stat.S_IXUSR else 0o644


def tar_bytes(entries, epoch):
    """entries: sorted (name, data-or-None for dir, mode)."""
    buf = io.BytesIO()
    with tarfile.open(fileobj=buf, mode="w", format=tarfile.USTAR_FORMAT) as tar:
        for name, data, mode in entries:
            info = tarfile.TarInfo(name)
            info.mtime, info.uid, info.gid, info.uname, info.gname = epoch, 0, 0, "", ""
            info.mode = mode
            if data is None:
                info.type = tarfile.DIRTYPE
                tar.addfile(info)
            else:
                info.size = len(data)
                tar.addfile(info, io.BytesIO(data))
    return buf.getvalue()


def gzip_bytes(data, epoch):
    buf = io.BytesIO()
    with gzip.GzipFile(filename="", mode="wb", fileobj=buf, mtime=epoch, compresslevel=9) as gz:
        gz.write(data)
    return buf.getvalue()


def tree_entries(src, prefix):
    entries = [(prefix.rstrip("/") + "/", None, 0o755)] if prefix else []
    for rel, full, is_dir in walk(src):
        name = (prefix + rel) if prefix else rel
        if is_dir:
            entries.append((name + "/", None, 0o755))
        else:
            with open(full, "rb") as f:
                entries.append((name, f.read(), file_mode(full)))
    return entries


def zip_bytes(entries, epoch):
    import time
    stamp = time.gmtime(max(epoch, 315532800))[:6]
    buf = io.BytesIO()
    with zipfile.ZipFile(buf, "w") as z:
        for name, data, mode in entries:
            info = zipfile.ZipInfo(name, date_time=stamp)
            info.create_system = 3
            if data is None:
                info.external_attr = (0o40000 | mode) << 16 | 0x10
                z.writestr(info, b"")
            else:
                info.external_attr = (0o100000 | mode) << 16
                info.compress_type = zipfile.ZIP_DEFLATED
                z.writestr(info, data, compresslevel=9)
    return buf.getvalue()


def cmd_archive(a):
    entries = tree_entries(a.src, a.prefix)
    if a.format == "zip":
        data = zip_bytes(entries, a.epoch)
    else:
        data = gzip_bytes(tar_bytes(entries, a.epoch), a.epoch)
    write_bytes(a.out, data)


def cmd_tree_hash(a):
    h = hashlib.sha256()
    for rel, full, is_dir in walk(a.dir):
        if is_dir:
            h.update(f"d {rel}\n".encode())
        else:
            h.update(f"f {rel} {file_mode(full):o} {sha256_file(full)}\n".encode())
    print(h.hexdigest())


# ---- OCI layouts

def safe_extract(tar_path, dest):
    """Extract regular files and directories only, rejecting links and escaping names."""
    with tarfile.open(tar_path, "r:*") as tar:
        for m in tar.getmembers():
            name = m.name[2:] if m.name.startswith("./") else m.name
            if not name or name == ".":
                continue
            if name.startswith("/") or ".." in name.split("/"):
                raise Denied(f"{os.path.basename(tar_path)}: unsafe member {m.name!r}")
            target = os.path.join(dest, name)
            if m.isdir():
                os.makedirs(target, exist_ok=True)
            elif m.isfile():
                if m.size > MAX_MEMBER:
                    raise Denied(f"{os.path.basename(tar_path)}: member {m.name!r} is too large")
                os.makedirs(os.path.dirname(target), exist_ok=True)
                with tar.extractfile(m) as src, open(target, "wb") as out:
                    shutil.copyfileobj(src, out)
            else:
                raise Denied(f"{os.path.basename(tar_path)}: member {m.name!r} is not a regular file")


def read_blob(layout, digest):
    if not isinstance(digest, str) or not digest.startswith("sha256:") or not SHA_RE.match(digest[7:]):
        raise Denied(f"OCI layout: malformed digest {digest!r}")
    path = os.path.join(layout, "blobs", "sha256", digest[7:])
    if not os.path.isfile(path):
        raise Denied(f"OCI layout: blob {digest} is missing")
    with open(path, "rb") as f:
        data = f.read()
    if sha256_bytes(data) != digest[7:]:
        raise Denied(f"OCI layout: blob {digest} does not match its digest")
    return data


def platform_key(p):
    return f"{p.get('os')}/{p.get('architecture')}" + (f"/{p['variant']}" if p.get("variant") else "")


def cmd_oci_merge(a):
    work = tempfile.mkdtemp(prefix="we-oci-")
    try:
        blobs, descs = {}, []
        for layout_tar in a.layouts:
            src = os.path.join(work, str(len(descs)))
            os.makedirs(src)
            safe_extract(layout_tar, src)
            index = json.loads(read_file(os.path.join(src, "index.json")))
            manifests = [d for d in index.get("manifests", []) if d.get("mediaType") == OCI_MANIFEST]
            if len(manifests) != 1 or "platform" not in manifests[0]:
                raise SystemExit(f"{layout_tar}: expected exactly one platform manifest")
            desc = manifests[0]
            manifest = json.loads(read_blob(src, desc["digest"]))
            for d in [desc, manifest["config"], *manifest["layers"]]:
                blobs[d["digest"]] = read_blob(src, d["digest"])
            descs.append({k: desc[k] for k in ("mediaType", "digest", "size", "platform", "annotations") if k in desc})
        descs.sort(key=lambda d: platform_key(d["platform"]))
        image_index = canonical({"schemaVersion": 2, "mediaType": OCI_INDEX, "manifests": descs,
                                 "annotations": {"org.opencontainers.image.version": a.ref}})
        index_digest = "sha256:" + sha256_bytes(image_index)
        blobs[index_digest] = image_index
        root = canonical({"schemaVersion": 2, "mediaType": OCI_INDEX, "manifests": [{
            "mediaType": OCI_INDEX, "digest": index_digest, "size": len(image_index),
            "annotations": {"org.opencontainers.image.ref.name": a.ref}}]})
        entries = [("blobs/", None, 0o755), ("blobs/sha256/", None, 0o755)]
        entries += [(f"blobs/sha256/{d[7:]}", blobs[d], 0o644) for d in sorted(blobs)]
        entries += [("index.json", root, 0o644), ("oci-layout", canonical({"imageLayoutVersion": "1.0.0"}), 0o644)]
        write_bytes(a.out, tar_bytes(sorted(entries, key=lambda e: e[0]), a.epoch))
        print(json.dumps({"index_digest": index_digest,
                          "platforms": {platform_key(d["platform"]): d["digest"] for d in descs}}, sort_keys=True))
    finally:
        shutil.rmtree(work, ignore_errors=True)


def read_file(path):
    with open(path, "rb") as f:
        return f.read()


# ---- SDK staging

def cmd_sdk_stage(a):
    pkg = json.loads(read_file(os.path.join(a.sdk, "package.json")))
    pkg["version"] = a.version.lstrip("v")
    for key in ("scripts", "devDependencies"):
        pkg.pop(key, None)
    os.makedirs(a.out)
    write_bytes(os.path.join(a.out, "package.json"), (json.dumps(pkg, indent=2) + "\n").encode())
    shutil.copy(os.path.join(a.sdk, "README.md"), a.out)
    for name in NOTICES[:2]:
        shutil.copy(os.path.join(a.root, name), a.out)
    shutil.copytree(os.path.join(a.sdk, "dist"), os.path.join(a.out, "dist"))


# ---- manifest

def kind_of(name, version):
    if name == f"wrongendpoint-sdk-{version.lstrip('v')}.tgz":
        return "sdk", None
    if name == f"wrongendpoint_{version}_oci.tar":
        return "oci-layout", None
    m = re.match(r"^wrongendpoint_(.+)_([a-z0-9]+)_([a-z0-9]+)\.(tar\.gz|zip)$", name)
    if m and m.group(1) == version:
        return "archive", f"{m.group(2)}/{m.group(3)}"
    m = re.match(r"^" + PROVIDER + r"_(.+)_([a-z0-9]+)_([a-z0-9]+)\.zip$", name)
    if m and m.group(1) == version.lstrip("v"):
        return "provider", f"{m.group(2)}/{m.group(3)}"
    return None, None


def sums_text(artifacts):
    return "".join(f"{x['sha256']}  {x['name']}\n" for x in artifacts).encode()


def cmd_manifest(a):
    inputs = json.loads(read_file(a.inputs))
    artifacts = []
    for name in sorted(os.listdir(a.dist)):
        if name in (MANIFEST, SUMS):
            continue
        kind, platform = kind_of(name, a.version)
        if kind is None:
            raise SystemExit(f"unexpected file in release directory: {name}")
        path = os.path.join(a.dist, name)
        row = {"name": name, "kind": kind, "sha256": sha256_file(path), "size": os.path.getsize(path)}
        if platform:
            row["platform"] = platform
        row.update(inputs.get("artifact_inputs", {}).get(name, {}))
        artifacts.append(row)
    providers = sorted(x["platform"] for x in artifacts if x["kind"] == "provider")
    manifest = {
        "schema": MANIFEST_SCHEMA,
        "version": a.version,
        "revision": a.revision,
        "source_dirty": a.dirty == "true",
        "source_date_epoch": a.epoch,
        "build_inputs": inputs["build_inputs"],
        "matrix": {
            "archives": sorted(x["platform"] for x in artifacts if x["kind"] == "archive"),
            "providers": providers,
            "images": sorted(inputs["image"]["platforms"]),
            "build_host": inputs["build_host"],
            "build_mode": {t: ("native" if t == inputs["build_host"] else "cross") for t in TARGETS},
        },
        "provider": {"present": bool(providers)},
        "sdk": {"package": "@wrongendpoint/sdk", "version": a.version.lstrip("v"),
                "file": f"wrongendpoint-sdk-{a.version.lstrip('v')}.tgz"},
        "image": inputs["image"],
        "artifacts": artifacts,
    }
    write_bytes(os.path.join(a.dist, MANIFEST), pretty(manifest))
    write_bytes(os.path.join(a.dist, SUMS), sums_text(artifacts))


def cmd_decision(a):
    manifest_bytes = read_file(os.path.join(a.artifacts, MANIFEST))
    manifest = json.loads(manifest_bytes)
    decision = {
        "schema": DECISION_SCHEMA,
        "decision": a.status,
        "revision": a.revision or manifest["revision"],
        "version": a.version or manifest["version"],
        "manifest_sha256": sha256_bytes(manifest_bytes),
        "artifacts": {x["name"]: x["sha256"] for x in manifest["artifacts"]},
        "image": {"index_digest": manifest["image"]["index_digest"], "platforms": manifest["image"]["platforms"]},
        "qualification": a.label,
    }
    write_bytes(a.out, pretty(decision))


# ---- verification

def require(cond, message):
    if not cond:
        raise Denied(message)


def tar_members(path, kind):
    try:
        with tarfile.open(path, "r:gz") as tar:
            return {m.name: m for m in tar.getmembers()}
    except (tarfile.TarError, OSError, EOFError) as e:
        raise Denied(f"{kind} {os.path.basename(path)} is not a readable tar.gz: {e}")


def member_digest_tar(path, name):
    with tarfile.open(path, "r:gz") as tar:
        m = tar.getmember(name)
        with tar.extractfile(m) as f:
            return sha256_bytes(f.read())


def check_names(names, label):
    for n in names:
        require(not n.startswith("/") and ".." not in n.split("/"), f"{label}: unsafe member {n!r}")


def verify_archive(path, row, version):
    os_, arch = row["platform"].split("/")
    ext = ".exe" if os_ == "windows" else ""
    root = f"wrongendpoint_{version}_{os_}_{arch}/"
    want = [root + SERVER + ext, root + CLI + ext] + [root + n for n in NOTICES]
    digests = {}
    if os_ == "windows":
        require(row["name"].endswith(".zip"), f"{row['name']}: Windows archives must be zip")
        try:
            with zipfile.ZipFile(path) as z:
                names = z.namelist()
                check_names(names, row["name"])
                for w in want:
                    require(w in names, f"{row['name']}: missing {w}")
                for b in want[:2]:
                    digests[b[len(root):].removesuffix(ext)] = sha256_bytes(z.read(b))
        except zipfile.BadZipFile as e:
            raise Denied(f"{row['name']}: not a readable zip: {e}")
    else:
        require(row["name"].endswith(".tar.gz"), f"{row['name']}: archives must be tar.gz")
        members = tar_members(path, "archive")
        check_names(members, row["name"])
        for w in want:
            require(w in members and members[w].isfile(), f"{row['name']}: missing {w}")
        for b in want[:2]:
            require(members[b].mode & 0o111, f"{row['name']}: {b} is not executable")
            digests[b[len(root):]] = member_digest_tar(path, b)
    recorded = row.get("binaries", {})
    require(recorded == digests, f"{row['name']}: binaries differ from the recorded build outputs")
    return digests


def verify_sdk(path, version):
    members = tar_members(path, "SDK package")
    check_names(members, "SDK package")
    require("package/package.json" in members, "SDK package: missing package/package.json")
    require(any(n.startswith("package/dist/") and n.endswith(".js") for n in members), "SDK package: missing dist JavaScript")
    with tarfile.open(path, "r:gz") as tar:
        with tar.extractfile("package/package.json") as f:
            pkg = json.loads(f.read())
    require(pkg.get("name") == "@wrongendpoint/sdk", "SDK package: wrong package name")
    require(pkg.get("version") == version.lstrip("v"), f"SDK package: version {pkg.get('version')!r} does not match {version}")


def verify_provider(path, row, version):
    os_ = row["platform"].split("/")[0]
    binary = f"{PROVIDER}_v{version.lstrip('v')}" + (".exe" if os_ == "windows" else "")
    try:
        with zipfile.ZipFile(path) as z:
            names = z.namelist()
    except zipfile.BadZipFile as e:
        raise Denied(f"{row['name']}: not a readable zip: {e}")
    check_names(names, row["name"])
    require(binary in names, f"{row['name']}: missing {binary}")


def verify_oci(path, manifest, version, linux_binaries):
    work = tempfile.mkdtemp(prefix="we-verify-oci-")
    try:
        safe_extract(path, work)
        layout = json.loads(read_file(os.path.join(work, "oci-layout")))
        require(layout.get("imageLayoutVersion") == "1.0.0", "OCI layout: unsupported layout version")
        for name in os.listdir(os.path.join(work, "blobs", "sha256")):
            require(sha256_file(os.path.join(work, "blobs", "sha256", name)) == name, f"OCI layout: blob {name} was altered")
        root = json.loads(read_file(os.path.join(work, "index.json")))
        require(len(root.get("manifests", [])) == 1, "OCI layout: expected one image index")
        top = root["manifests"][0]
        require(top.get("annotations", {}).get("org.opencontainers.image.ref.name") == version,
                "OCI layout: image reference does not match the version")
        require(top.get("digest") == manifest["image"]["index_digest"], "OCI layout: index digest differs from the manifest")
        index = json.loads(read_blob(work, top["digest"]))
        require(index.get("mediaType") == OCI_INDEX, "OCI layout: top-level object is not an image index")
        found = {}
        for d in index.get("manifests", []):
            key = platform_key(d.get("platform", {}))
            found[key] = d["digest"]
            m = json.loads(read_blob(work, d["digest"]))
            require(m.get("mediaType") == OCI_MANIFEST, f"OCI layout: {key} is not an image manifest")
            config = json.loads(read_blob(work, m["config"]["digest"]))
            require(platform_key(config) == key, f"OCI layout: {key} config names another platform")
            image_bins = {}
            for layer in m["layers"]:
                data = read_blob(work, layer["digest"])
                require(len(data) == layer["size"], f"OCI layout: {key} layer size mismatch")
                if layer.get("mediaType") in (OCI_LAYER, "application/vnd.docker.image.rootfs.diff.tar.gzip"):
                    with tarfile.open(fileobj=io.BytesIO(data), mode="r:gz") as tar:
                        for member in tar.getmembers():
                            n = member.name.lstrip("./")
                            if member.isfile() and n in (f"usr/local/bin/{SERVER}", f"usr/local/bin/{CLI}"):
                                with tar.extractfile(member) as f:
                                    image_bins[os.path.basename(n)] = sha256_bytes(f.read())
            require(image_bins == linux_binaries.get(key), f"OCI layout: {key} binaries differ from the {key} archive")
        require(sorted(found) == IMAGE_PLATFORMS, f"OCI layout: platforms {sorted(found)} are not {IMAGE_PLATFORMS}")
        require(found == manifest["image"]["platforms"], "OCI layout: platform manifest digests differ from the manifest")
    finally:
        shutil.rmtree(work, ignore_errors=True)


def cmd_verify(a):
    try:
        summary = verify(a)
    except Denied as e:
        print(f"release-gate: DENY: {e}", file=sys.stderr)
        return 1
    except (OSError, ValueError, KeyError, TypeError, AttributeError, tarfile.TarError) as e:
        print(f"release-gate: DENY: malformed release evidence ({type(e).__name__}: {e})", file=sys.stderr)
        return 1
    print(json.dumps(summary, sort_keys=True))
    return 0


def verify(a):
    require(VERSION_RE.match(a.version), f"version {a.version!r} is not vMAJOR.MINOR.PATCH[-PRERELEASE]")
    require(REVISION_RE.match(a.revision), "revision must be a full 40-character lowercase commit SHA")
    decision = json.loads(read_file(a.decision))
    require(decision.get("schema") == DECISION_SCHEMA, "decision has an unknown schema")
    require(decision.get("decision") == "READY", f"decision is {decision.get('decision')!r}, not READY")
    require(decision.get("revision") == a.revision, f"decision is for revision {decision.get('revision')}, not {a.revision}")
    require(decision.get("version") == a.version, f"decision is for version {decision.get('version')}, not {a.version}")

    dist = a.artifacts
    require(os.path.isdir(dist), f"artifact directory {dist} is missing")
    manifest_path = os.path.join(dist, MANIFEST)
    require(os.path.isfile(manifest_path), f"{MANIFEST} is missing")
    manifest_bytes = read_file(manifest_path)
    require(sha256_bytes(manifest_bytes) == decision.get("manifest_sha256"), "release manifest differs from the qualified manifest")
    manifest = json.loads(manifest_bytes)
    require(manifest.get("schema") == MANIFEST_SCHEMA, "release manifest has an unknown schema")
    require(manifest.get("version") == a.version and manifest.get("revision") == a.revision,
            "release manifest names another version or revision")
    require(manifest.get("source_dirty") is False, "release manifest was built from a modified source tree")
    inputs = manifest.get("build_inputs", {})
    require(inputs.get("ldflags") == LDFLAGS.format(version=a.version), "release manifest records unexpected ldflags")
    require(inputs.get("cgo_enabled") == "0" and inputs.get("goflags") == "-trimpath", "release manifest records unexpected Go flags")
    require(manifest.get("matrix", {}).get("archives") == sorted(TARGETS), "archive matrix differs from the pinned targets")
    require(manifest.get("matrix", {}).get("images") == IMAGE_PLATFORMS, "image matrix differs from the pinned platforms")
    present = manifest.get("provider", {}).get("present")
    require(manifest["matrix"].get("providers") == (sorted(TARGETS) if present else []), "provider matrix is incomplete")

    artifacts = manifest.get("artifacts", [])
    names = [x["name"] for x in artifacts]
    require(names == sorted(set(names)), "release manifest lists duplicate or unsorted artifacts")
    require(decision.get("artifacts") == {x["name"]: x["sha256"] for x in artifacts},
            "artifact digests differ from the qualified artifact digests")
    require(decision.get("image") == {"index_digest": manifest["image"]["index_digest"], "platforms": manifest["image"]["platforms"]},
            "OCI index or platform digests differ from the qualified digests")
    on_disk = sorted(n for n in os.listdir(dist) if n not in (MANIFEST, SUMS))
    for n in names:
        require(n in on_disk, f"artifact {n} is missing")
    extra = sorted(set(on_disk) - set(names))
    require(not extra, f"unlisted files in the artifact directory: {', '.join(extra)}")
    for x in artifacts:
        require(NAME_RE.match(x["name"]), f"unsafe artifact name {x['name']!r}")
        path = os.path.join(dist, x["name"])
        require(os.path.isfile(path) and not os.path.islink(path), f"artifact {x['name']} is not a regular file")
        require(os.path.getsize(path) == x["size"] and sha256_file(path) == x["sha256"], f"artifact {x['name']} was altered")
        kind, platform = kind_of(x["name"], a.version)
        require(kind == x["kind"] and platform == x.get("platform"), f"artifact {x['name']} does not belong to {a.version}")
    sums_path = os.path.join(dist, SUMS)
    require(os.path.isfile(sums_path) and read_file(sums_path) == sums_text(artifacts), f"{SUMS} differs from the manifest")

    linux_binaries = {}
    for x in artifacts:
        path = os.path.join(dist, x["name"])
        if x["kind"] == "archive":
            digests = verify_archive(path, x, a.version)
            if x["platform"].startswith("linux/"):
                linux_binaries[x["platform"]] = digests
        elif x["kind"] == "sdk":
            verify_sdk(path, a.version)
        elif x["kind"] == "provider":
            verify_provider(path, x, a.version)
    require(sorted(x["platform"] for x in artifacts if x["kind"] == "archive") == sorted(TARGETS), "archive set is incomplete")
    require([x["kind"] for x in artifacts].count("sdk") == 1, "SDK package is missing")
    oci = [x for x in artifacts if x["kind"] == "oci-layout"]
    require(len(oci) == 1, "OCI layout is missing")
    verify_oci(os.path.join(dist, oci[0]["name"]), manifest, a.version, linux_binaries)
    return {"version": a.version, "revision": a.revision, "manifest_sha256": decision["manifest_sha256"],
            "artifacts": len(artifacts), "image_index": manifest["image"]["index_digest"]}


# ---- synthetic fixture for the self-test

def fake_binary(label):
    return b"\x7fELF-synthetic " + label.encode() + b"\n"


def cmd_fixture(a):
    """A complete, internally consistent release directory built from synthetic binaries."""
    dist, version, epoch = a.out, a.version, a.epoch
    os.makedirs(dist)
    work = tempfile.mkdtemp(prefix="we-fixture-")
    try:
        artifact_inputs, linux = {}, {}
        for target in TARGETS:
            os_, arch = target.split("/")
            ext = ".exe" if os_ == "windows" else ""
            root = f"wrongendpoint_{version}_{os_}_{arch}/"
            bins = {SERVER: fake_binary(f"{SERVER} {target} {version}"), CLI: fake_binary(f"{CLI} {target} {version}")}
            notices = NOTICES[:-1] if a.defect == "missing-notices" and target == "darwin/amd64" else NOTICES
            entries = [(root, None, 0o755)] + [(root + n, f"{n} text\n".encode(), 0o644) for n in notices]
            entries += [(root + b + ext, data, 0o755) for b, data in bins.items()]
            entries.sort(key=lambda e: e[0])
            name = f"wrongendpoint_{version}_{os_}_{arch}." + ("zip" if os_ == "windows" else "tar.gz")
            data = zip_bytes(entries, epoch) if os_ == "windows" else gzip_bytes(tar_bytes(entries, epoch), epoch)
            write_bytes(os.path.join(dist, name), data)
            digests = {b: sha256_bytes(d) for b, d in bins.items()}
            artifact_inputs[name] = {"binaries": digests}
            if os_ == "linux":
                linux[target] = dict(bins)
                if a.defect == "image-binary" and target == "linux/arm64":
                    linux[target][SERVER] = fake_binary("unqualified server")
            pname = f"{PROVIDER}_{version.lstrip('v')}_{os_}_{arch}.zip"
            pentries = [(f"{PROVIDER}_v{version.lstrip('v')}{ext}", fake_binary(f"provider {target}"), 0o755)]
            write_bytes(os.path.join(dist, pname), zip_bytes(pentries, epoch))
        sdk_version = "0.1.0" if a.defect == "sdk-version" else version.lstrip("v")
        pkg = {"name": "@wrongendpoint/sdk", "version": sdk_version, "type": "module", "main": "./dist/index.js"}
        sdk = [("package/README.md", b"sdk\n", 0o644), ("package/dist/index.js", b"export const ok = true;\n", 0o644),
               ("package/package.json", pretty(pkg), 0o644)]
        write_bytes(os.path.join(dist, f"wrongendpoint-sdk-{version.lstrip('v')}.tgz"), gzip_bytes(tar_bytes(sdk, epoch), epoch))
        layouts = []
        for target in IMAGE_PLATFORMS:
            os_, arch = target.split("/")
            layer = gzip_bytes(tar_bytes([("usr/", None, 0o755), ("usr/local/", None, 0o755), ("usr/local/bin/", None, 0o755)] +
                                         [(f"usr/local/bin/{b}", d, 0o755) for b, d in sorted(linux[target].items())], epoch), epoch)
            config = canonical({"architecture": arch, "os": os_, "rootfs": {"type": "layers", "diff_ids": []}, "config": {}})
            man = canonical({"schemaVersion": 2, "mediaType": OCI_MANIFEST,
                             "config": {"mediaType": OCI_CONFIG, "digest": "sha256:" + sha256_bytes(config), "size": len(config)},
                             "layers": [{"mediaType": OCI_LAYER, "digest": "sha256:" + sha256_bytes(layer), "size": len(layer)}]})
            idx = canonical({"schemaVersion": 2, "mediaType": OCI_INDEX, "manifests": [{
                "mediaType": OCI_MANIFEST, "digest": "sha256:" + sha256_bytes(man), "size": len(man),
                "platform": {"architecture": arch, "os": os_}}]})
            entries = [("blobs/", None, 0o755), ("blobs/sha256/", None, 0o755), ("index.json", idx, 0o644),
                       ("oci-layout", canonical({"imageLayoutVersion": "1.0.0"}), 0o644)]
            entries += [(f"blobs/sha256/{sha256_bytes(b)}", b, 0o644) for b in (layer, config, man)]
            path = os.path.join(work, f"{arch}.tar")
            write_bytes(path, tar_bytes(sorted(entries, key=lambda e: e[0]), epoch))
            layouts.append(path)
        merged = subprocess.run([sys.executable, "-I", os.path.abspath(__file__), "oci-merge", "--epoch", str(epoch),
                                 "--ref", version, "--out", os.path.join(dist, f"wrongendpoint_{version}_oci.tar"), *layouts],
                                check=True, capture_output=True, text=True).stdout
        image = json.loads(merged)
        image["layout"] = f"wrongendpoint_{version}_oci.tar"
        inputs = {"build_inputs": {"ldflags": LDFLAGS.format(version=version), "cgo_enabled": "0", "goflags": "-trimpath",
                                   "label": "synthetic self-test fixture"},
                  "build_host": "linux/arm64", "image": image, "artifact_inputs": artifact_inputs}
        inputs_path = os.path.join(work, "inputs.json")
        write_bytes(inputs_path, pretty(inputs))
        dirty = "true" if a.defect == "dirty-source" else "false"
        cmd_manifest(argparse.Namespace(dist=dist, version=version, revision=a.revision, dirty=dirty,
                                        epoch=epoch, inputs=inputs_path))
    finally:
        shutil.rmtree(work, ignore_errors=True)


def main():
    p = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    sub = p.add_subparsers(dest="cmd", required=True)
    s = sub.add_parser("archive")
    s.add_argument("--format", choices=["tar.gz", "zip"], required=True)
    s.add_argument("--epoch", type=int, required=True)
    s.add_argument("--prefix", default="")
    s.add_argument("--out", required=True)
    s.add_argument("src")
    s = sub.add_parser("oci-merge")
    s.add_argument("--epoch", type=int, required=True)
    s.add_argument("--ref", required=True)
    s.add_argument("--out", required=True)
    s.add_argument("layouts", nargs="+")
    s = sub.add_parser("tree-hash")
    s.add_argument("dir")
    s = sub.add_parser("sdk-stage")
    for f in ("--sdk", "--root", "--version", "--out"):
        s.add_argument(f, required=True)
    s = sub.add_parser("manifest")
    for f in ("--dist", "--version", "--revision", "--dirty", "--inputs"):
        s.add_argument(f, required=True)
    s.add_argument("--epoch", type=int, required=True)
    s = sub.add_parser("decision")
    s.add_argument("--artifacts", required=True)
    s.add_argument("--status", choices=["READY", "BLOCKED"], required=True)
    s.add_argument("--label", required=True, help="who or what qualified the release")
    s.add_argument("--revision")
    s.add_argument("--version")
    s.add_argument("--out", required=True)
    s = sub.add_parser("verify")
    for f in ("--decision", "--revision", "--version", "--artifacts"):
        s.add_argument(f, required=True)
    s = sub.add_parser("fixture")
    for f in ("--out", "--version", "--revision"):
        s.add_argument(f, required=True)
    s.add_argument("--epoch", type=int, default=1700000000)
    s.add_argument("--defect", choices=["image-binary", "missing-notices", "sdk-version", "dirty-source"],
                   help="write an internally consistent release with this defect")
    a = p.parse_args()
    handler = {"archive": cmd_archive, "oci-merge": cmd_oci_merge, "tree-hash": cmd_tree_hash, "sdk-stage": cmd_sdk_stage,
               "manifest": cmd_manifest, "decision": cmd_decision, "verify": cmd_verify, "fixture": cmd_fixture}[a.cmd]
    return handler(a) or 0


if __name__ == "__main__":
    sys.exit(main())
