"""Inspect only the disposable restored volume mounted at /restore."""
from pathlib import Path
import sqlite3
import sys


def check(root, application):
    filename, tables = {
        'paperless': ('db.sqlite3', {'documents_document', 'auth_user'}),
    }[application]
    paths = list(root.rglob(filename))
    if len(paths) != 1:
        raise ValueError(f'Expected one restored {filename}, found {len(paths)}')
    # WAL/hot-journal recovery may write to this disposable clone.
    with sqlite3.connect(paths[0]) as database:
        if database.execute('PRAGMA integrity_check').fetchall() != [('ok',)]:
            raise ValueError('SQLite integrity check failed')
        present = {r[0] for r in database.execute("SELECT name FROM sqlite_master WHERE type='table'")}
        if not tables <= present:
            raise ValueError(f'Missing application tables: {tables - present}')
        if application == 'paperless':
            count = 0
            media = (root / 'media/documents/originals').resolve()
            for ident, filename in database.execute('SELECT id, filename FROM documents_document'):
                if filename:
                    path = (media / filename).resolve()
                else:
                    # Legacy/default storage can derive the filename from the
                    # document primary key instead of storing a custom path.
                    matches = list(media.glob(f'{ident:07d}.*'))
                    if len(matches) != 1:
                        raise ValueError('A document original is missing or ambiguous')
                    path = matches[0].resolve()
                if not path.is_relative_to(media) or not path.is_file() or path.stat().st_size == 0:
                    raise ValueError('A document original is missing, empty, or outside the restored media directory')
                count += 1
            print(f'Paperless: verified {count} document originals')
    print(f'{application}: restored database passes integrity and schema checks')


if __name__ == '__main__':
    check(Path('/restore'), sys.argv[1])
