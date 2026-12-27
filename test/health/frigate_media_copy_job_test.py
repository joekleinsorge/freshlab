"""The copy Job copies every recording Frigate still lists, and no other.

The move to a new claim must carry over every recording Frigate still lists
(docs/longhorn-rebuild-recovery.md, Frigate's copies stay off metal1). A copy
of one Frigate has already expired is never served and is written onto a P300
voter only to be deleted again. Names, sizes and times are from the
2026-12-27 copy's source listing; 2026-12-22/14/front/00.02 is one of the 46
segments Frigate listed then that the old claim did not hold.

Needs bash 4, GNU date and rsync, as in the VolSync mover image.
"""
import importlib.util
import os
from pathlib import Path
import subprocess
import tempfile
import unittest

path = Path(__file__).resolve().parents[2] / 'scripts/copy-frigate-media.py'
spec = importlib.util.spec_from_file_location('copy_frigate_media', path)
module = importlib.util.module_from_spec(spec)
spec.loader.exec_module(module)

LISTED = 'recordings/2026-12-26/22/front/03.08.mp4'
EXPIRED = 'recordings/2026-12-26/22/front/05.08.mp4'
OLD_LISTED = 'recordings/2026-12-22/14/back/49.34.mp4'
NOT_ON_SOURCE = 'recordings/2026-12-22/14/front/00.02.mp4'
UNLISTED_HOUR = 'recordings/2026-12-25/12/front/16.57.mp4'
SNAPSHOT = 'clips/front-1797951056.088446-7ljjr3-clean.webp'
SOURCE = {
    LISTED: (3960193, 1798322603),
    EXPIRED: (4379339, 1798322723),
    OLD_LISTED: (2110058, 1797950987),
    UNLISTED_HOUR: (2830987, 1798201030),
    SNAPSHOT: (267672, 1797951062),
}
# Frigate's list at the resume: recordings/ is left off, as the watcher writes it.
RECORDINGS = [LISTED, OLD_LISTED, NOT_ON_SOURCE]


def run_job(root):
    for rel, (size, mtime) in SOURCE.items():
        f = root / 'source/frigate' / rel
        f.parent.mkdir(parents=True, exist_ok=True)
        f.write_bytes(b'\0' * size)
        os.utime(f, (mtime, mtime))
    (root / 'target/frigate').mkdir(parents=True)
    (root / 'scripts').mkdir()
    (root / 'scripts/bwlimit-kib').write_text('1000000')
    (root / 'scripts/recordings').write_text(
        ''.join(p[len('recordings/'):] + '\n' for p in RECORDINGS))
    # A retention far past the fixture's dates keeps every hour inside it.
    env = {**os.environ, 'MODE': 'copy', 'RETAIN_HOURS': '1000000', 'COPY_ROOT': str(root)}
    return subprocess.run(['bash', '-c', module.COPY_SH], env=env, capture_output=True, text=True)


def target_files(root):
    base = root / 'target/frigate'
    return {str(f.relative_to(base)): (f.stat().st_size, int(f.stat().st_mtime))
            for f in base.rglob('*') if f.is_file()}


class FrigateMediaCopyJobTest(unittest.TestCase):
    def test_job_copies_listed_recordings_and_clips_only(self):
        with tempfile.TemporaryDirectory() as scratch:
            root = Path(scratch)
            result = run_job(root)
            self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
            self.assertEqual(target_files(root), {p: SOURCE[p] for p in (LISTED, OLD_LISTED, SNAPSHOT)})
            self.assertIn('skipped recordings/2026-12-25/12: Frigate lists none of it', result.stdout)


if __name__ == '__main__':
    unittest.main()
