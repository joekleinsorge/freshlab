"""What the Frigate media copy's check reports missing, and what it deletes.

Moving Frigate to a new claim must carry over every recording and clip Frigate
still lists (docs/longhorn-rebuild-recovery.md, Frigate's copies stay off
metal1), and AGENTS.md forbids a storage change that destroys data. The check
may delete only copies of files Frigate has itself expired, and copies rsync
left unfinished. Paths, sizes and times are from the 2026-12-27 copy's listing.
"""
import importlib.util
from pathlib import Path
import tempfile
import unittest

path = Path(__file__).resolve().parents[2] / 'scripts/copy-frigate-media.py'
spec = importlib.util.spec_from_file_location('copy_frigate_media', path)
module = importlib.util.module_from_spec(spec)
spec.loader.exec_module(module)

LISTED = 'recordings/2026-12-26/22/front/03.08.mp4'
EXPIRED = 'recordings/2026-12-26/22/front/05.08.mp4'
SNAPSHOT = 'clips/front-1797951056.088446-7ljjr3-clean.webp'
THUMB = 'clips/thumbs/front/1797951056.088446-7ljjr3.webp'
OLD_SNAPSHOT = 'clips/front-1797951064.526419-gnng4r-clean.webp'
OLD_THUMB = 'clips/thumbs/front/1797951064.526419-gnng4r.webp'
REVIEW = 'clips/review/thumb-front-1797951056.29008-iw4im5.webp'
OLD_REVIEW = 'clips/review/thumb-front-1797951146.276164-kdfta2.webp'
PREVIEW = 'clips/previews/front/1797951600.06715-1797955200.111451.mp4'
RESTART_FRAME = 'clips/preview_restart_cache/preview_back-1798333200.112661.webp'
# Event b14m0r still has its clip, but Frigate deleted its snapshot on the new
# claim by 2026-12-27 and cleared has_snapshot.
UNSNAPPED = 'clips/front-1798101969.804928-b14m0r-clean.webp'
UNSNAPPED_THUMB = 'clips/thumbs/front/1798101969.804928-b14m0r.webp'

SOURCE = {
    LISTED: (3960193, 1798322603),
    EXPIRED: (4379339, 1798322723),
    SNAPSHOT: (267672, 1797951062),
    THUMB: (3902, 1797951061),
    OLD_SNAPSHOT: (268482, 1797951076),
    OLD_THUMB: (4758, 1797951076),
    REVIEW: (4646, 1797951056),
    OLD_REVIEW: (6014, 1797951146),
    PREVIEW: (3593489, 1797955204),
    RESTART_FRAME: (3238, 1798333200),
    UNSNAPPED: (30838, 1798101973),
    UNSNAPPED_THUMB: (324, 1798101972),
}
# Frigate's rows after the copy: the 05.08 segment, event gnng4r and review
# kdfta2 expired while it ran.
DATABASE = {
    'recordings': {LISTED: 1798322588.0, 'recordings/2026-12-27/02/front/02.31.mp4': 1798338151.0},
    'event_ids': {'1797951056.088446-7ljjr3', '1798101969.804928-b14m0r'},
    'snapshot_ids': {'1797951056.088446-7ljjr3'},
    'paths': {REVIEW, PREVIEW},
}


class FrigateMediaCopyCheckTest(unittest.TestCase):
    def test_complete_copy_deletes_only_what_frigate_expired(self):
        target = {p: v for p, v in SOURCE.items() if p != RESTART_FRAME}
        target['recordings/2026-12-27/02/front/02.31.mp4'] = (4120558, 1798338161)
        result = module.compare(SOURCE, target, DATABASE)
        self.assertEqual(result['missing'], [])
        self.assertEqual(result['differs'], [])
        self.assertEqual(result['expired'],
                         sorted([EXPIRED, OLD_SNAPSHOT, OLD_THUMB, OLD_REVIEW, UNSNAPPED]))

    def test_listed_file_absent_or_changed_on_target_fails_the_check(self):
        target = dict(SOURCE)
        del target[SNAPSHOT]
        target[LISTED] = (1048576, 1798322603)
        result = module.compare(SOURCE, target, DATABASE)
        self.assertEqual(result['missing'], [SNAPSHOT])
        self.assertEqual(result['differs'], [LISTED])
        self.assertNotIn(LISTED, result['expired'])

    def test_snapshot_frigate_deleted_is_not_missing_but_its_thumbnail_is(self):
        target = {p: v for p, v in SOURCE.items() if p not in (UNSNAPPED, UNSNAPPED_THUMB)}
        result = module.compare(SOURCE, target, DATABASE)
        self.assertEqual(result['missing'], [UNSNAPPED_THUMB])

    def test_restart_frames_are_neither_required_nor_deleted(self):
        result = module.compare(SOURCE, dict(SOURCE), DATABASE)
        self.assertNotIn(RESTART_FRAME, result['missing'])
        self.assertNotIn(RESTART_FRAME, result['expired'])

    def test_check_reads_the_listing_the_inventory_saved(self):
        # A suspended copy Job has no pod, so the check after an ended copy
        # reads the inventory's file; these two lines are from the 2026-12-27 one.
        with tempfile.TemporaryDirectory() as scratch:
            saved = Path(scratch) / 'listing.tsv'
            saved.write_text('clips/front-1798101969.804928-b14m0r-clean.webp\t30838\t1798101973\n'
                             'recordings/2026-12-26/22/front/03.08.mp4\t3960193\t1798322603\n')
            self.assertEqual(module.read_listing(saved), {UNSNAPPED: (30838, 1798101973),
                                                          LISTED: (3960193, 1798322603)})

    def test_unfinished_rsync_copy_is_found_beside_its_source(self):
        target = {LISTED: SOURCE[LISTED],
                  'recordings/2026-12-26/22/front/.05.08.mp4.Hq3xZa': (2097152, 1798338000),
                  'recordings/2026-12-27/02/front/.02.41.mp4.Hq3xZa': (2097152, 1798338000)}
        result = module.compare(SOURCE, target, DATABASE)
        self.assertEqual(result['partial'], ['recordings/2026-12-26/22/front/.05.08.mp4.Hq3xZa'])


if __name__ == '__main__':
    unittest.main()
