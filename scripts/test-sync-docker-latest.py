"""Exercise Docker latest repair without registry credentials or network access."""
import hashlib
import json
import os
from pathlib import Path
import subprocess
import tempfile
import unittest


ROOT = Path(__file__).resolve().parent.parent
IMAGE = "antennarr/antennarr"
DIGEST = "sha256:" + "a" * 64


class SyncLatestTests(unittest.TestCase):
    def sync(self, *, latest="v1.1.1", registry_digest=DIGEST, readback=DIGEST, corrupt=False):
        with tempfile.TemporaryDirectory() as folder:
            fixture = Path(folder)
            ref = f"{IMAGE}@{DIGEST}\n"
            (fixture / "IMAGE-DIGEST.txt").write_text(ref)
            checksum = "0" * 64 if corrupt else hashlib.sha256(ref.encode()).hexdigest()
            (fixture / "SHA256SUMS").write_text(f"{checksum}  IMAGE-DIGEST.txt\n")
            (fixture / "gh").write_text("""#!/bin/sh
case "$1 $2" in
  'api --paginate') echo '[[{"tag_name":"v1.1.0"},{"tag_name":"v1.1.1"},{"tag_name":"v1.2.0-alpha.3","prerelease":true}]]';;
  'api repos/test/fixture/releases/latest') echo "$LATEST";;
  'release download') test "$3" = v1.1.1 && cp "$FIXTURE/IMAGE-DIGEST.txt" "$FIXTURE/SHA256SUMS" "$7";;
  *) exit 1;;
esac
""")
            (fixture / "docker").write_text("""#!/bin/sh
case "$1 $2 $3" in
  'buildx imagetools inspect')
    case "$4" in
      antennarr/antennarr:v1.1.1) printf '{"digest":"%s"}\\n' "$REGISTRY_DIGEST";;
      antennarr/antennarr:latest) printf '{"digest":"%s"}\\n' "$READBACK";;
      *) exit 1;;
    esac;;
  'buildx imagetools create') echo "$*" >> "$FIXTURE/writes";;
  *) exit 1;;
esac
""")
            for name in ("gh", "docker"):
                (fixture / name).chmod(0o755)
            env = dict(os.environ, PATH=folder + os.pathsep + os.environ["PATH"],
                       GITHUB_REPOSITORY="test/fixture", FIXTURE=folder, REGISTRY_DIGEST=registry_digest, READBACK=readback,
                       LATEST=json.dumps(dict(tag_name=latest, draft=False, prerelease=False, immutable=True)))
            result = subprocess.run(["bash", "scripts/sync-docker-latest.sh"], cwd=ROOT, env=env,
                                    capture_output=True, text=True)
            writes = fixture / "writes"
            return result, writes.read_text().splitlines() if writes.exists() else []

    def test_retags_only_the_verified_digest(self):
        result, writes = self.sync()
        self.assertEqual(0, result.returncode, result.stderr)
        self.assertEqual(writes, [f"buildx imagetools create --tag {IMAGE}:latest {IMAGE}@{DIGEST}"])

    def test_mismatches_stop_before_writing(self):
        for case in (dict(latest="v1.1.0"), dict(latest="v1.2.0-alpha.3"),
                     dict(registry_digest="sha256:" + "b" * 64), dict(corrupt=True)):
            with self.subTest(case=case):
                result, writes = self.sync(**case)
                self.assertNotEqual(0, result.returncode)
                self.assertEqual([], writes)

    def test_wrong_latest_readback_fails(self):
        result, writes = self.sync(readback="sha256:" + "b" * 64)
        self.assertNotEqual(0, result.returncode)
        self.assertEqual(len(writes), 1)


if __name__ == "__main__":
    unittest.main()
