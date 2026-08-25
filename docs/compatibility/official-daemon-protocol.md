# Official CloudSQLite daemon protocol contract

Reference snapshot: [`third_party/cloudsqlite/2026-07-14/`](../../third_party/cloudsqlite/2026-07-14/), Fossil check-in `50e099ad7bf1d12d`.

The Go implementation must derive framing and field encoding from the pinned C
implementation (`bcvRecvMsg`/`bcvSendMsg` and the `BcvMessage` definitions). This
document records the message-level contract; it is not permission to invent a
JSON or SQL RPC replacement.

## Connection model

- Client connects to the daemon's configured IPv4 address/port.
- The client sends `HELLO` for a container/database and receives `HELLO_REPLY`.
- The daemon mode is read-only for database files; SQL remains in the client
  process and only VFS/block operations cross the socket.
- `PASS` is used for secure-container authentication and returns a 16-byte
  encryption key in `PASS_REPLY`.
- A client sends `END` with its MRU information when a read transaction ends.

## Message IDs

| ID | Direction | Message |
| ---: | --- | --- |
| `0x01` | client → daemon | `HELLO` |
| `0x02` | daemon → client | `HELLO_REPLY` |
| `0x03` | daemon → client | `REPLY` |
| `0x04` | client → daemon | `ATTACH` |
| `0x05` | client → daemon | `VTAB` |
| `0x06` | daemon → client | `VTAB_REPLY` |
| `0x07` | client → daemon | `DETACH` |
| `0x08` | client → daemon | `READ` |
| `0x09` | daemon → client | `READ_REPLY` |
| `0x0a` | client → daemon | `END` |
| `0x0b` | client → daemon | `CMD` |
| `0x0c` | client → daemon | `PASS` |
| `0x0d` | daemon → client | `PASS_REPLY` |
| `0x0e` | client → daemon | `PREFETCH` |
| `0x0f` | daemon → client | `PREFETCH_REPLY` |

The authoritative field layouts are `BcvMessage` and its component structs in
`third_party/cloudsqlite/2026-07-14/src/bcv_int.h`. The authoritative byte
framing is the pinned `bcvSendMsg`/`bcvRecvMsg` implementation. Scalar U32/U64
fields are network byte order, but the official U32 arrays used by MRU and
READ_REPLY are appended as raw native-endian memory by
`bcvBufferMsgU32Array`; the Go codec preserves that compatibility detail.

## READ_REPLY cache leases

A READ_REPLY does not describe only the requested block: the daemon scans
every block of the database and reports the cache slot of each resident
block whose LRU tick falls inside the current min-tick window
(`bdHandleReadMsg`/`bdFindMinTick` in the pinned `blockcachevfsd.c`), and it
takes a lease (`nRef`) on every block it reports. The lease is released
when the owning connection starts its next READ, sends END, or
disconnects.

Consequences the Go implementation and conformance tests must preserve:

- A connection cannot lease a single block in isolation: any READ (or
  prefetch-triggered reply) leases every resident block inside the
  min-tick window. With a cache smaller than the database, the window is
  `min-tick`-bounded, so the oldest resident blocks are reported as slot 0
  and stay unleased.
- Leased blocks cannot be evicted; a download that needs a slot while the
  whole cache is leased extends the cache file instead of evicting.
- END MRU arrays and the MRU array of a subsequent READ may only name
  blocks the connection currently leases; the daemon asserts on any other
  index.

## Implemented conformance fixtures

The black-box conformance suite covers:

1. HELLO/HELLO_REPLY metadata and block geometry;
2. READ/READ_REPLY cache-map, concurrent pin, multi-block eviction and MRU behavior;
3. END lease release and client disconnect cleanup;
4. PREFETCH/PREFETCH_REPLY counters and cancellation;
5. ATTACH/DETACH lifecycle and busy conditions;
6. VTAB/VTAB_REPLY for `bcv_container`, `bcv_database`, `bcv_block` and
   `bcv_http_log`;
7. PASS/PASS_REPLY, invalid credentials, key delivery and encrypted cache I/O;
8. malformed length/type/error frames and daemon restart behavior.
