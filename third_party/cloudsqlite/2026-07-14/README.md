# Official CloudSQLite reference sources

This directory contains the source/header subset used to align the CBS daemon,
cache and secure-container implementation with the official CloudSQLite
implementation.

- Upstream: https://sqlite.org/cloudsqlite
- Fossil check-in: `50e099ad7bf1d12d` (`2026-07-14 14:11:20.031Z`)
- Source tree: `src/blockcachevfs.c`, `src/blockcachevfsd.c`,
  `src/blockcachevfs.h`, `src/bcvutil.c`, `src/bcvutil.h`, `src/bcvencrypt.c`,
  `src/bcvencrypt.h`, `src/bcv_int.h`, `src/bcvmodule.c`,
  `src/bcvmodule.h`, `src/bcvlog.c`, `src/simplexml.c`, and `src/simplexml.h`

The files were fetched from the upstream Fossil `raw` endpoint at the pinned
check-in. SHA-256 values are recorded below so protocol and cache changes can
be reviewed against an immutable reference snapshot.

```text
18c5333693c4e3be97b57a3bded21736b51adbc6246e737ca2305891973f0024  src/blockcachevfsd.c
2857d6b31fb4ddd9d20fa88223230a56648bcda00d6a35ce3cc68725f8cb24a8  src/bcvmodule.h
3cbba6b23ea105f270d95e04733b2af2de4437423906f1fe5b8563883d862bf5  src/bcvmodule.c
4104f9b79946c9b7ee3e23414c3842dd65ef7c3bba0c23174b2b581cc153e64e  src/bcvencrypt.c
4d0d82b75e68182cefd07b9242057983f95c9e7495d8900f88d3e1440cc1c768  src/bcvencrypt.h
6457d89985ec09d2ed2cfb3b0d7e2a9d9f3877b827d6553f207db9d1e108f041  src/blockcachevfs.c
688dc47500eeb25e9bedc634c50ffbe6cb7067d691c1f65bb13231ee8b15a132  src/bcvutil.h
849a72ff94c270c58a036e916805c49b73d2897e8e8e7ac32e157a54c0ce7c22  src/blockcachevfs.h
bc51e30ae59ef3a4fd1b60edee437d8679bb8ca081ffc871a08b1f7b04237bc0  src/bcv_int.h
cef69433e94297d4c39f1785ab5fccb12bfd8097ee54ed535f0f87d3caacef66  src/bcvutil.c
bcdaa09032b8f0eb7185cd959c71586abe9777b7cbd639685a8b816ca4cb6e75  src/bcvlog.c
d75007e8315c56d9448f332f511a6f6ba7fac46a2f242c80920890a703f12746  src/simplexml.c
2c7214590658230cd8e0de8057a91aed0ad19245cb96cf149374777ac02886e6  src/simplexml.h
```

Upstream licensing and notices are retained in the imported source files.
