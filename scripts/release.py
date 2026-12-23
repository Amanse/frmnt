#!/usr/bin/env python3
"""Build and publish a verified, immutable frmnt release bundle.

Network commands are confined to prepare/publish; sign only reads the prepared
identity, archive and a private key file. None of the commands modify tags.
"""

import argparse
import gzip
import hashlib
import json
import os
from pathlib import Path
import re
import subprocess
import sys
import tarfile
import tempfile
import time

REPO = "Amanse/frmnt"
REPO_ID = 1503625443
MANIFEST = "release-manifest.json"
SIGNATURE = "release-manifest.sig"
CHECKSUMS = "SHA256SUMS"
MINIMUM_OS = "14.0"
MAX_ARCHIVE = 512 << 20
# v0.2.0 through v0.2.2 have signed sequences 1 through 3. This floor
# also prevents reuse if somebody removes that initial release history.
SEQUENCE_FLOOR = 3
TAG_PATTERN = re.compile(r"v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\Z")
SHA_PATTERN = re.compile(r"[0-9a-f]{64}\Z")
COMMIT_PATTERN = re.compile(r"[0-9a-f]{40}\Z")


class ReleaseError(Exception):
    pass


def require(condition, message):
    if not condition:
        raise ReleaseError(message)


def version(tag):
    match = TAG_PATTERN.fullmatch(tag)
    require(match is not None, "release tag must be a stable vMAJOR.MINOR.PATCH")
    return tuple(int(component) for component in match.groups())


def sequence_number(text):
    require(re.fullmatch(r"[1-9][0-9]{0,19}", str(text)) is not None, "sequence must be a positive integer")
    value = int(text)
    require(value < 1 << 64, "sequence exceeds uint64")
    return value


def asset_name(tag):
    version(tag)
    return f"frmnt_{tag[1:]}_darwin_arm64.tar.gz"


def sha256(path):
    require(path.is_file() and not path.is_symlink(), f"not a regular file: {path.name}")
    with path.open("rb") as file:
        return hashlib.file_digest(file, "sha256").hexdigest()


def write_json(path, data):
    path.write_text(json.dumps(data, indent=2, sort_keys=True) + "\n", encoding="utf-8")


def read_json(path):
    return json.loads(path.read_text(encoding="utf-8"))


def command(*args, capture=True):
    # Credentials are supplied in the step environment, never in argv.
    return subprocess.run(args, check=True, stdout=subprocess.PIPE if capture else None).stdout


def create_archive(binary, license_file, output):
    require(not output.exists(), "archive output already exists")
    # Explicit metadata and gzip timestamp keep equivalent builds byte-identical.
    with output.open("xb") as raw:
        with gzip.GzipFile(filename="", fileobj=raw, mode="wb", mtime=0) as compressed:
            with tarfile.open(fileobj=compressed, mode="w", format=tarfile.USTAR_FORMAT) as archive:
                for source, name, mode in ((binary, "frmnt", 0o755), (license_file, "LICENSE", 0o644)):
                    require(source.is_file() and not source.is_symlink(), f"not a regular file: {source}")
                    entry = tarfile.TarInfo(name)
                    entry.size = source.stat().st_size
                    entry.mode = mode
                    entry.mtime = 0
                    with source.open("rb") as handle:
                        archive.addfile(entry, handle)


def validate_archive(path):
    require(path.is_file() and not path.is_symlink() and 0 < path.stat().st_size <= MAX_ARCHIVE, "archive size or type invalid")
    with tarfile.open(path, "r:gz") as archive:
        names = {"frmnt": 0o755, "LICENSE": 0o644}
        for member in archive:
            require(member.name in names and member.isfile(), "archive contains an unexpected member")
            require(member.size > 0 and member.size <= MAX_ARCHIVE, "archive member size invalid")
            require(member.mode == names.pop(member.name), "archive member mode invalid")
        require(not names, "archive missing frmnt or LICENSE")


class GitHub:
    def api(self, endpoint, *args):
        return command("gh", "api", endpoint, *args)

    def get(self, endpoint):
        return json.loads(self.api(endpoint))

    def pages(self, endpoint):
        return [item for page in json.loads(self.api(endpoint, "--paginate", "--slurp")) for item in page]

    def repository(self):
        return self.get(f"repos/{REPO}")

    def tag_commit(self, tag):
        # A bare commit-ish can resolve to a same-named branch. Follow the
        # exact refs/tags object and peel annotated tags up to a fixed bound.
        version(tag)
        ref = self.get(f"repos/{REPO}/git/ref/tags/{tag}")
        require(ref["ref"] == f"refs/tags/{tag}", "remote tag ref differs")
        obj = ref["object"]
        for _ in range(8):
            sha = obj["sha"]
            require(COMMIT_PATTERN.fullmatch(sha) is not None, "invalid tag object SHA")
            if obj["type"] == "commit":
                return sha
            require(obj["type"] == "tag", "tag does not resolve to a commit")
            annotated = self.get(f"repos/{REPO}/git/tags/{sha}")
            require(annotated["sha"] == sha, "annotated tag identity differs")
            obj = annotated["object"]
        raise ReleaseError("tag indirection exceeds limit")

    def releases(self):
        return self.pages(f"repos/{REPO}/releases?per_page=100")

    def assets(self, release_id):
        require(type(release_id) is int and release_id > 0, "invalid release ID")
        return self.pages(f"repos/{REPO}/releases/{release_id}/assets?per_page=100")

    def download_proof(self, asset, destination, limit):
        require(0 < asset["size"] <= limit, f"remote proof size invalid: {asset['name']}")
        require(type(asset["id"]) is int and asset["id"] > 0, "invalid asset ID")
        data = self.api(f"repos/{REPO}/releases/assets/{asset['id']}", "-H", "Accept: application/octet-stream")
        require(len(data) == asset["size"] and len(data) <= limit, "remote proof length differs")
        destination.write_bytes(data)
        assert_asset(asset, destination)

    def create_draft(self, tag, commit, selected_sequence):
        notes = (
            f"Official signed Apple Silicon macOS release, deployment target {MINIMUM_OS}.\n\n"
            f"Source commit: `{commit}`. Signed sequence: {selected_sequence}. "
            "The build passed race-enabled tests, vet, and an isolated self-management smoke test before publication.\n\n"
            "Upgrade with `frmnt self upgrade`. For initial installation, follow the "
            "[signed installation procedure](https://github.com/Amanse/frmnt#install).\n"
        )
        command("gh", "release", "create", tag, "--repo", REPO, "--verify-tag", "--draft", "--title", f"frmnt {tag}", "--notes", notes, capture=False)

    def upload(self, tag, path):
        command("gh", "release", "upload", tag, str(path), "--repo", REPO, capture=False)

    def publish(self, tag):
        command("gh", "release", "edit", tag, "--repo", REPO, "--draft=false", "--latest", capture=False)


def index_assets(assets):
    result = {}
    for asset in assets:
        name = asset["name"]
        require(name not in result, f"duplicate remote asset: {name}")
        result[name] = asset
    return result


def asset_ready(asset):
    digest = asset.get("digest") or ""
    return asset.get("state") == "uploaded" and digest.startswith("sha256:") and SHA_PATTERN.fullmatch(digest[7:]) is not None


def assert_asset(asset, path):
    require(asset_ready(asset), f"asset is not uploaded with a SHA-256 digest: {path.name}")
    require(asset["name"] == path.name and asset["size"] == path.stat().st_size, f"remote asset name/size differs: {path.name}")
    require(asset["digest"] == "sha256:" + sha256(path), f"remote asset digest differs: {path.name}")
    require(type(asset["id"]) is int and asset["id"] > 0, f"invalid asset ID: {path.name}")


def ensure_asset(github, tag, release_id, path):
    assets = index_assets(github.assets(release_id))
    if path.name not in assets:
        github.upload(tag, path)
    # GitHub may take a few seconds to expose the new asset's digest.
    for _ in range(8):
        found = index_assets(github.assets(release_id)).get(path.name)
        if found is not None and asset_ready(found):
            assert_asset(found, path)
            return found
        time.sleep(2)
    raise ReleaseError(f"asset identity unavailable; preserve draft and retry: {path.name}")


def verify_proof(signer, directory):
    return json.loads(command(str(signer), "verify", "--manifest", str(directory / MANIFEST), "--signature", str(directory / SIGNATURE)))


def validate_proof_identity(proof, release, archive):
    tag = release["tag_name"]
    require(proof["repository_id"] == REPO_ID and proof["repo"] == REPO.lower(), "signed repository differs")
    require(proof["release_id"] == release["id"] and proof["tag"] == tag, "signed release differs")
    require(proof["asset_id"] == archive["id"] and proof["asset"] == asset_name(tag), "signed asset identity differs")
    require(asset_ready(archive), "signed archive is unavailable or has no digest")
    require(proof["size"] == archive["size"] and "sha256:" + proof["sha256"] == archive["digest"], "signed archive differs from remote asset")
    return sequence_number(proof["sequence"])


def remote_proof(github, signer, release, assets):
    archive = assets.get(asset_name(release["tag_name"]))
    require(archive is not None, "signed release archive is missing")
    with tempfile.TemporaryDirectory(prefix="frmnt-release-proof-") as work:
        path = Path(work)
        github.download_proof(assets[MANIFEST], path / MANIFEST, 64 << 10)
        github.download_proof(assets[SIGNATURE], path / SIGNATURE, 1024)
        proof = verify_proof(signer, path)
    validate_proof_identity(proof, release, archive)
    return proof


def guard_history(github, signer, tag, selected_sequence):
    """Check every signed release, including drafts, before signing/publishing."""
    releases = github.releases()
    current = None
    highest = SEQUENCE_FLOOR
    seen = set()
    for release in releases:
        other_tag = release["tag_name"]
        require(other_tag not in seen, f"duplicate release tag: {other_tag}")
        seen.add(other_tag)
        assets = index_assets(github.assets(release["id"]))
        has_proof = MANIFEST in assets and SIGNATURE in assets
        if other_tag == tag:
            current = release
            require(not release["prerelease"], "target release is marked prerelease")
            if has_proof:
                proof = remote_proof(github, signer, release, assets)
                require(proof["sequence"] == selected_sequence, "target already has a different signed sequence")
            else:
                require(release["draft"], "published target lacks its signed proof")
            continue
        if not release["draft"]:
            require(version(other_tag) < version(tag), f"new release tag must be newer than {other_tag}")
        if has_proof:
            proof = remote_proof(github, signer, release, assets)
            highest = max(highest, proof["sequence"])
            continue
        partial = MANIFEST in assets or SIGNATURE in assets
        require(not partial, f"release {other_tag} has an incomplete signed proof; reconcile its draft before publishing")
        # v0.1.1 predates the signed release protocol.
        require(release["draft"] or other_tag == "v0.1.1", f"published release {other_tag} has no signed proof")
    # Other published newer versions fail above to prevent re-publishing older tags.
    require(selected_sequence > highest, f"sequence must exceed the signed high-water mark ({highest})")
    return current


def guard_repository(github, tag, commit):
    require(COMMIT_PATTERN.fullmatch(commit) is not None, "invalid source commit")
    repository = github.repository()
    require(repository["id"] == REPO_ID and repository["full_name"].lower() == REPO.lower(), "unexpected release repository")
    require(github.tag_commit(tag) == commit, "remote tag no longer points to the built commit")


def expected_files(tag):
    return {asset_name(tag), MANIFEST, SIGNATURE, CHECKSUMS}


def expected_checksums(directory, tag):
    return "".join(f"{sha256(directory / name)}  {name}\n" for name in (asset_name(tag), MANIFEST, SIGNATURE))


def verify_published(github, signer, release, directory, selected_sequence):
    tag = release["tag_name"]
    assets = index_assets(github.assets(release["id"]))
    require(set(assets) == expected_files(tag), "published release has unexpected or missing assets")
    assert_asset(assets[asset_name(tag)], directory / asset_name(tag))
    with tempfile.TemporaryDirectory(prefix="frmnt-release-published-") as work:
        path = Path(work)
        github.download_proof(assets[MANIFEST], path / MANIFEST, 64 << 10)
        github.download_proof(assets[SIGNATURE], path / SIGNATURE, 1024)
        github.download_proof(assets[CHECKSUMS], path / CHECKSUMS, 64 << 10)
        proof = verify_proof(signer, path)
        require(validate_proof_identity(proof, release, assets[asset_name(tag)]) == selected_sequence, "published sequence differs")
        expected = f"{sha256(directory / asset_name(tag))}  {asset_name(tag)}\n"
        expected += "".join(f"{sha256(path / name)}  {name}\n" for name in (MANIFEST, SIGNATURE))
        require((path / CHECKSUMS).read_text(encoding="utf-8") == expected, "published checksums differ")


def prepare(github, signer, tag, sequence, commit, directory, state_path):
    sequence = sequence_number(sequence)
    archive = directory / asset_name(tag)
    validate_archive(archive)
    guard_repository(github, tag, commit)
    release = guard_history(github, signer, tag, sequence)
    if release is None:
        github.create_draft(tag, commit, sequence)
        release = guard_history(github, signer, tag, sequence)
        require(release is not None and release["draft"], "draft creation could not be verified")
    if not release["draft"]:
        verify_published(github, signer, release, directory, sequence)
        latest = github.get(f"repos/{REPO}/releases/latest")
        require(latest["id"] == release["id"] and not latest["draft"] and not latest["prerelease"], "existing release is not latest")
        write_json(state_path, {"published": True, "tag": tag, "commit": commit, "sequence": sequence})
        print(f"{tag} is already published and verified")
        return
    assets = index_assets(github.assets(release["id"]))
    require(set(assets) <= expected_files(tag), "draft contains unexpected assets")
    if archive.name not in assets:
        require(not assets, "draft archive missing but proof assets exist")
    uploaded = ensure_asset(github, tag, release["id"], archive)
    state = {
        "published": False, "tag": tag, "commit": commit, "sequence": sequence,
        "repository_id": REPO_ID, "release_id": release["id"], "asset_id": uploaded["id"],
        "sha256": sha256(archive), "size": archive.stat().st_size,
    }
    latest = github.get(f"repos/{REPO}/releases/latest")
    previous_tag = latest["tag_name"]
    require(not latest["draft"] and not latest["prerelease"] and version(previous_tag) < version(tag), "unexpected previous stable release")
    # Only the original unsigned bootstrap lacks official release proof.
    if previous_tag != "v0.1.1":
        previous_assets = index_assets(github.assets(latest["id"]))
        remote_proof(github, signer, latest, previous_assets)
        state["previous_tag"] = previous_tag
    write_json(state_path, state)
    print(f"Prepared draft {release['id']} with verified archive asset {uploaded['id']}")


def sign(signer, directory, state_path, key_path):
    state = read_json(state_path)
    if state["published"]:
        return
    archive = directory / asset_name(state["tag"])
    require(state["repository_id"] == REPO_ID, "unexpected prepared repository")
    require(state["sha256"] == sha256(archive) and state["size"] == archive.stat().st_size, "archive changed after preparation")
    command(str(signer), "sign", "--key", str(key_path), "--archive", str(archive),
            "--repo-id", str(REPO_ID), "--release-id", str(state["release_id"]), "--asset-id", str(state["asset_id"]),
            "--tag", state["tag"], "--sequence", str(state["sequence"]), "--min-os", MINIMUM_OS,
            "--output", str(directory), capture=False)
    proof = verify_proof(signer, directory)
    release = {"id": state["release_id"], "tag_name": state["tag"]}
    asset = {"id": state["asset_id"], "name": archive.name, "size": state["size"], "digest": "sha256:" + state["sha256"], "state": "uploaded"}
    require(validate_proof_identity(proof, release, asset) == state["sequence"], "signed sequence differs")
    (directory / CHECKSUMS).write_text(expected_checksums(directory, state["tag"]), encoding="utf-8")


def publish(github, signer, directory, state_path):
    state = read_json(state_path)
    if state["published"]:
        return
    tag = state["tag"]
    sequence = state["sequence"]
    require((directory / CHECKSUMS).read_text(encoding="utf-8") == expected_checksums(directory, tag), "local checksums differ")
    guard_repository(github, tag, state["commit"])
    release = guard_history(github, signer, tag, sequence)
    require(release is not None and release["id"] == state["release_id"], "draft release identity changed")
    if not release["draft"]:
        verify_published(github, signer, release, directory, sequence)
        latest = github.get(f"repos/{REPO}/releases/latest")
        require(latest["id"] == release["id"] and not latest["draft"] and not latest["prerelease"], "existing release is not latest")
        return
    assets = index_assets(github.assets(release["id"]))
    require(set(assets) <= expected_files(tag), "draft contains unexpected assets")
    archive = assets.get(asset_name(tag))
    require(archive is not None and archive["id"] == state["asset_id"], "draft archive identity changed")
    assert_asset(archive, directory / asset_name(tag))
    proof = verify_proof(signer, directory)
    require(validate_proof_identity(proof, release, archive) == sequence, "signed sequence differs")
    # Check every existing proof before uploading anything, including the case
    # where an aborted run only uploaded one proof asset. Never clobber.
    for name in (MANIFEST, SIGNATURE, CHECKSUMS):
        if name in assets:
            assert_asset(assets[name], directory / name)
    for name in (MANIFEST, SIGNATURE, CHECKSUMS):
        ensure_asset(github, tag, release["id"], directory / name)
    # Recheck all remote identities, checksums and the sequence immediately before
    # publishing. This also catches a swapped asset between signing and upload.
    guard_repository(github, tag, state["commit"])
    release = guard_history(github, signer, tag, sequence)
    require(release is not None and release["id"] == state["release_id"], "draft identity changed before publication")
    assets = index_assets(github.assets(release["id"]))
    require(set(assets) == expected_files(tag), "remote asset set differs")
    for name, asset in assets.items():
        assert_asset(asset, directory / name)
    require(assets[asset_name(tag)]["id"] == state["asset_id"], "archive identity changed before publication")
    verify_published(github, signer, release, directory, sequence)
    if release["draft"]:
        github.publish(tag)
    latest = github.get(f"repos/{REPO}/releases/latest")
    require(latest["id"] == release["id"] and not latest["draft"] and not latest["prerelease"], "published release is not latest")
    verify_published(github, signer, latest, directory, sequence)
    print(f"Published and verified https://github.com/{REPO}/releases/tag/{tag}")


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    commands = parser.add_subparsers(dest="action", required=True)
    archive = commands.add_parser("archive")
    archive.add_argument("--binary", type=Path, required=True)
    archive.add_argument("--license", type=Path, required=True)
    archive.add_argument("--output", type=Path, required=True)
    for name in ("prepare", "sign", "publish"):
        step = commands.add_parser(name)
        step.add_argument("--signer", type=Path, required=True)
        step.add_argument("--directory", type=Path, required=True)
        step.add_argument("--state", type=Path, required=True)
        if name == "prepare":
            step.add_argument("--tag", required=True)
            step.add_argument("--sequence", required=True)
            step.add_argument("--commit", required=True)
        if name == "sign":
            step.add_argument("--key", type=Path, required=True)
    args = parser.parse_args()
    if args.action == "archive":
        create_archive(args.binary, args.license, args.output)
        validate_archive(args.output)
    elif args.action == "prepare":
        prepare(GitHub(), args.signer, args.tag, args.sequence, args.commit, args.directory, args.state)
    elif args.action == "sign":
        sign(args.signer, args.directory, args.state, args.key)
    elif args.action == "publish":
        publish(GitHub(), args.signer, args.directory, args.state)


if __name__ == "__main__":
    try:
        main()
    except (ReleaseError, OSError, ValueError, KeyError, subprocess.CalledProcessError, tarfile.TarError) as err:
        print(f"release: {err}", file=sys.stderr)
        sys.exit(1)
