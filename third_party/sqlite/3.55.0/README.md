# SQLite 3.55.0 reference source

This directory contains the unmodified SQLite 3.55.0 amalgamation used only to
build the conformance reference runner. It is not linked into CBS production
packages.

- Release: SQLite 3.55.0, 2026-12-07
- Official archive:
  `https://www.sqlite.org/2026/sqlite-amalgamation-3550000.zip`
- Official archive SHA3-256:
  `d1ae05ff834bde94ce8d795034d3727ea12fae09711b96703539ba580b824214`
- `SQLITE_SOURCE_ID`:
  `2026-12-07 14:18:39 c63252be05c68d554991a6c822b67595ea358916c16f2c27d1c611000e56a985`
- Upstream license: public domain; see `sqlite3.c` and
  <https://www.sqlite.org/copyright.html>.

The files `sqlite3.c`, `sqlite3.h` and `sqlite3ext.h` are extracted directly
from that archive. Do not edit them. Updating the reference version requires a
new versioned directory, provenance record and compatibility manifest.
