# SQLite 3.53.4 reference source

This directory contains the unmodified SQLite 3.53.4 amalgamation used only to
build the conformance reference runner. It is not linked into CBS production
packages.

- Release: SQLite 3.53.4, 2026-07-24
- Official archive:
  `https://www.sqlite.org/2026/sqlite-amalgamation-3530400.zip`
- Official archive SHA3-256:
  `628a44cfe82c66aed1ccbbe85a562d2e33ebe64b3288981ed76285612227934e16`
- `SQLITE_SOURCE_ID`:
  `2026-07-24 19:02:57 bf7c7f30031888f4e796e429ab3978879485813aaca6f641c7b33e4e09459bcc`
- Upstream license: public domain; see `sqlite3.c` and
  <https://www.sqlite.org/copyright.html>.

The files `sqlite3.c`, `sqlite3.h` and `sqlite3ext.h` are extracted directly
from that archive. Do not edit them. Updating the reference version requires a
new versioned directory, provenance record and compatibility manifest.
