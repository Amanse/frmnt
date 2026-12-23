"""Offline release helper fixtures; no live GitHub calls or production key access."""
import hashlib
import json
import sys
from pathlib import Path
import tempfile
import unittest
from unittest.mock import patch

import release as rel

TAG = "v0.2.3"
COMMIT = "a" * 40

FAKE_SIGNER = f"""#!{sys.executable}
import hashlib
import json
import pathlib
import sys

args = sys.argv[1:]
if not args:
    raise SystemExit(2)
if args[0] == "verify":
    opts = dict(zip(args[1::2], args[2::2]))
    if pathlib.Path(opts["--signature"]).read_text().strip() not in ("f" * 128, "fixture signature"):
        raise SystemExit(1)
    print(pathlib.Path(opts["--manifest"]).read_text(), end="")
    raise SystemExit(0)
if args[0] == "sign":
    opts = dict(zip(args[1::2], args[2::2]))
    archive = pathlib.Path(opts["--archive"])
    data = archive.read_bytes()
    manifest = {{
        "schema": 1, "repo": "amanse/frmnt",
        "repository_id": int(opts["--repo-id"]), "release_id": int(opts["--release-id"]),
        "asset_id": int(opts["--asset-id"]), "tag": opts["--tag"],
        "sequence": int(opts["--sequence"]), "platform": "darwin/arm64",
        "minimum_os": opts["--min-os"], "asset": archive.name,
        "size": len(data), "sha256": hashlib.sha256(data).hexdigest(),
        "launcher_protocol": 1, "state_schema_min": 1, "state_schema_max": 1,
    }}
    output = pathlib.Path(opts["--output"])
    (output / "release-manifest.json").write_text(json.dumps(manifest, sort_keys=True), encoding="utf-8")
    (output / "release-manifest.sig").write_text("f" * 128 + "\\n", encoding="utf-8")
    print("Signed", opts["--tag"], manifest["sha256"])
    raise SystemExit(0)
raise SystemExit(2)
"""


class FakeGitHub:
    def __init__(self):
        self.entries = []
        self.files = {}
        self.remote_assets = {}
        self.uploads = []
        self.published = []
        self.next_id = 100
        self.latest_id = None

    def repository(self):
        return {"id": rel.REPO_ID, "full_name": rel.REPO}

    def tag_commit(self, tag):
        return COMMIT

    def releases(self):
        return self.entries

    def get(self, endpoint):
        if endpoint.endswith("/releases/latest"):
            return next(entry for entry in self.entries if entry["id"] == self.latest_id)
        raise AssertionError(endpoint)

    def assets(self, release_id):
        return list(self.remote_assets[release_id].values())

    def create(self, tag, draft=True):
        entry = {"id": self.next_id, "tag_name": tag, "draft": draft, "prerelease": False}
        self.next_id += 1
        self.entries.append(entry)
        self.remote_assets[entry["id"]] = {}
        if not draft:
            self.latest_id = entry["id"]
        return entry

    def create_draft(self, tag, commit, selected_sequence):
        assert commit == COMMIT
        self.create(tag)

    def add_asset(self, release, name, data):
        assert name not in self.remote_assets[release["id"]]
        asset = {"id": self.next_id, "name": name, "size": len(data), "state": "uploaded",
                 "digest": "sha256:" + hashlib.sha256(data).hexdigest()}
        self.next_id += 1
        self.remote_assets[release["id"]][name] = asset
        self.files[asset["id"]] = data
        return asset

    def download_proof(self, asset, destination, limit):
        data = self.files[asset["id"]]
        assert len(data) <= limit
        destination.write_bytes(data)
        rel.assert_asset(asset, destination)

    def upload(self, tag, path):
        release = next(entry for entry in self.entries if entry["tag_name"] == tag)
        assert release["draft"]
        self.uploads.append(path.name)
        self.add_asset(release, path.name, path.read_bytes())

    def publish(self, tag):
        release = next(entry for entry in self.entries if entry["tag_name"] == tag)
        assert release["draft"]
        release["draft"] = False
        self.latest_id = release["id"]
        self.published.append(tag)


def proof_for(release, archive, sequence):
    return {"repo": rel.REPO.lower(), "repository_id": rel.REPO_ID, "release_id": release["id"],
            "tag": release["tag_name"], "asset": archive["name"], "asset_id": archive["id"],
            "sha256": archive["digest"][7:], "size": archive["size"], "sequence": sequence}


def fake_verify(_signer, directory):
    # Real signature verification is covered by cmd/frmnt-release-sign tests.
    if (directory / rel.SIGNATURE).read_bytes() != b"fixture signature":
        raise rel.ReleaseError("invalid test signature")
    return rel.read_json(directory / rel.MANIFEST)


class ReleaseTest(unittest.TestCase):
    def setUp(self):
        self.work = tempfile.TemporaryDirectory()
        self.addCleanup(self.work.cleanup)
        self.root = Path(self.work.name)
        self.bundle = self.root / "bundle"
        self.bundle.mkdir()
        self.archive = self.bundle / rel.asset_name(TAG)
        self.state = self.root / "state.json"
        self.signer = self.root / "test-signer"
        self.binary = self.root / "frmnt"
        self.notice = self.root / "LICENSE"
        self.binary.write_bytes(b"fixture binary")
        self.notice.write_bytes(b"fixture license")
        rel.create_archive(self.binary, self.notice, self.archive)
        self.github = FakeGitHub()
        self.add_signed("v0.2.2", 3, draft=False)
        self.verifier = patch.object(rel, "verify_proof", side_effect=fake_verify)
        self.verifier.start()
        self.addCleanup(self.verifier.stop)

    def add_signed(self, tag, sequence, draft=True):
        release = self.github.create(tag, draft=draft)
        archive = self.github.add_asset(release, rel.asset_name(tag), b"previous archive")
        self.github.add_asset(release, rel.MANIFEST, json.dumps(proof_for(release, archive, sequence)).encode())
        self.github.add_asset(release, rel.SIGNATURE, b"fixture signature")
        return release

    def prepare(self, sequence=4):
        rel.prepare(self.github, self.signer, TAG, sequence, COMMIT, self.bundle, self.state)

    def local_proof(self, sequence=4):
        target = next(entry for entry in self.github.entries if entry["tag_name"] == TAG)
        archive = self.github.remote_assets[target["id"]][self.archive.name]
        rel.write_json(self.bundle / rel.MANIFEST, proof_for(target, archive, sequence))
        (self.bundle / rel.SIGNATURE).write_bytes(b"fixture signature")
        (self.bundle / rel.CHECKSUMS).write_text(rel.expected_checksums(self.bundle, TAG), encoding="utf-8")
        return target

    def test_archive_is_repeatable_and_contains_license(self):
        second = self.root / "second.tar.gz"
        rel.create_archive(self.binary, self.notice, second)
        self.assertEqual(rel.sha256(second), rel.sha256(self.archive))
        rel.validate_archive(second)

    def test_remote_ref_peels_exact_annotated_tag(self):
        github = rel.GitHub()
        tag_sha = "b" * 40
        ref = {"ref": f"refs/tags/{TAG}", "object": {"type": "tag", "sha": tag_sha}}
        annotated = {"sha": tag_sha, "object": {"type": "commit", "sha": COMMIT}}
        with patch.object(github, "get", side_effect=(ref, annotated)) as api:
            self.assertEqual(github.tag_commit(TAG), COMMIT)
            self.assertEqual(api.call_args_list[0].args, (f"repos/{rel.REPO}/git/ref/tags/{TAG}",))
            self.assertEqual(api.call_args_list[1].args, (f"repos/{rel.REPO}/git/tags/{tag_sha}",))
        ref["object"]["type"] = "tree"
        with patch.object(github, "get", return_value=ref):
            with self.assertRaisesRegex(rel.ReleaseError, "does not resolve to a commit"):
                github.tag_commit(TAG)

    def test_rejects_invalid_tag_sequence_and_old_history(self):
        for tag in ("v1.0.0-rc1", "v01.2.3", "../tag", "$(bad)"):
            with self.assertRaises(rel.ReleaseError):
                rel.version(tag)
        for sequence in ("0", "-1", "4.5", "01", str(1 << 64)):
            with self.assertRaises(rel.ReleaseError):
                rel.sequence_number(sequence)
        with self.assertRaisesRegex(rel.ReleaseError, "high-water"):
            self.prepare(3)
        self.assertEqual(self.github.uploads, [])
        self.assertEqual(len(self.github.entries), 1)

    def test_signed_draft_consumes_sequence_and_partial_other_draft_blocks(self):
        self.add_signed("v0.2.4", 4)
        with self.assertRaisesRegex(rel.ReleaseError, "high-water"):
            self.prepare(4)
        partial = self.github.create("v0.2.5")
        self.github.add_asset(partial, rel.MANIFEST, b"incomplete proof")
        with self.assertRaisesRegex(rel.ReleaseError, "incomplete signed proof"):
            self.prepare(5)

    def test_previous_remote_proof_identity_must_match(self):
        latest = self.github.entries[0]
        bad = self.github.remote_assets[latest["id"]][rel.asset_name("v0.2.2")]
        bad["digest"] = "sha256:" + "0" * 64
        with self.assertRaisesRegex(rel.ReleaseError, "signed archive differs"):
            self.prepare()

    def test_draft_resume_reuses_exact_asset_and_denies_rebuild(self):
        self.prepare()
        identity = rel.read_json(self.state)
        self.assertEqual(identity["previous_tag"], "v0.2.2")
        self.prepare()
        self.assertEqual(rel.read_json(self.state), identity)
        self.assertEqual(self.github.uploads, [self.archive.name])
        self.binary.write_bytes(b"different binary")
        self.archive.unlink()
        rel.create_archive(self.binary, self.notice, self.archive)
        with self.assertRaisesRegex(rel.ReleaseError, "remote asset (name/size|digest) differs"):
            self.prepare()
        self.assertEqual(self.github.uploads, [self.archive.name])

    def test_publish_only_after_complete_remote_proofs_and_repeat_is_noop(self):
        self.prepare()
        target = self.local_proof()
        rel.publish(self.github, self.signer, self.bundle, self.state)
        self.assertFalse(target["draft"])
        self.assertEqual(self.github.published, [TAG])
        self.assertEqual(set(self.github.remote_assets[target["id"]]), rel.expected_files(TAG))
        # If publication succeeded but the run ended before recording state,
        # rerunning publish verifies the exact published release and exits.
        rel.publish(self.github, self.signer, self.bundle, self.state)
        self.assertEqual(self.github.published, [TAG])
        self.prepare()
        self.assertTrue(rel.read_json(self.state)["published"])
        rel.publish(self.github, self.signer, self.bundle, self.state)
        self.assertEqual(self.github.published, [TAG])

    def test_retry_does_not_overwrite_conflicting_partial_proof(self):
        self.prepare()
        target = self.local_proof()
        self.github.add_asset(target, rel.SIGNATURE, b"different signature")
        with self.assertRaisesRegex(rel.ReleaseError, "remote asset (name/size|digest) differs"):
            rel.publish(self.github, self.signer, self.bundle, self.state)
        self.assertTrue(target["draft"])
        self.assertNotIn(rel.MANIFEST, self.github.remote_assets[target["id"]])
        self.assertFalse(self.github.published)

    def test_asset_identity_change_after_prepare_blocks_publish(self):
        self.prepare()
        target = self.local_proof()
        self.github.remote_assets[target["id"]][self.archive.name]["id"] += 1
        with self.assertRaisesRegex(rel.ReleaseError, "draft archive identity changed"):
            rel.publish(self.github, self.signer, self.bundle, self.state)
        self.assertTrue(target["draft"])
        self.assertFalse(self.github.published)

    def test_sign_contract_and_publish_resume_after_partial_proof_upload(self):
        self.prepare()
        self.verifier.stop()
        signer = self.root / "fake-signer"
        signer.write_text(FAKE_SIGNER, encoding="utf-8")
        signer.chmod(0o755)
        rel.sign(signer, self.bundle, self.state, self.root / "test-key")
        target = next(entry for entry in self.github.entries if entry["tag_name"] == TAG)
        archive = self.github.remote_assets[target["id"]][self.archive.name]
        expected = proof_for(target, archive, 4)
        expected.update({
            "schema": 1, "platform": "darwin/arm64", "minimum_os": "14.0",
            "launcher_protocol": 1, "state_schema_min": 1, "state_schema_max": 1,
        })
        self.assertEqual(rel.verify_proof(signer, self.bundle), expected)
        self.assertEqual(
            (self.bundle / rel.CHECKSUMS).read_text(encoding="utf-8"),
            rel.expected_checksums(self.bundle, TAG),
        )
        # Simulate a crash after the manifest proof was uploaded but before the
        # signature and checksums were uploaded. Retrying must continue safely.
        self.github.add_asset(target, rel.MANIFEST, (self.bundle / rel.MANIFEST).read_bytes())
        before = list(self.github.uploads)
        rel.publish(self.github, signer, self.bundle, self.state)
        self.assertFalse(target["draft"])
        self.assertEqual(self.github.published, [TAG])
        self.assertEqual(self.github.uploads, before + [rel.SIGNATURE, rel.CHECKSUMS])
        self.assertEqual(
            set(self.github.remote_assets[target["id"]]), rel.expected_files(TAG)
        )


if __name__ == "__main__":
    unittest.main()
