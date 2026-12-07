---
model: opus
effort: low
pr: batch
automerge: false
---

# SQL Server: an RPC parameter's declared PLP length sizes an allocation before any byte is read

## Problem

Found by the security scan of 2026-12-07 (finding M3). Severity: Medium (CVSS 6.5, availability). Any authenticated proxy user with a SQL Server grant can trigger it, `read_only` included. The allocation happens while the RPC is parsed (`parseRPC`, called from `internal/proxy/mssql/intercept.go:114`), before any grant control runs, so a request that is then refused has already done the damage.

`readPLPValue` (`internal/proxy/mssql/typeinfo.go:470-507`) reads the 8-byte PLP total of a `(max)` value and, whenever it is below `maxMessageSize` (16 MiB, `packet.go:93`), pre-sizes the buffer from it: `make([]byte, 0, total)` (`typeinfo.go:484-486`). The total is entirely client-supplied, and the value can then end at once with a zero-length chunk. `parseRPCRequest` keeps every parameter (`rpc.go:275-287`), so the allocations stay live together.

Measured with a scratch test on `parseRPC`: a 1,710-byte RPC message of 100 `varbinary(max)` parameters, each declaring a total just under 16 MiB and carrying no data, makes `HeapAlloc` grow by about 1.6 GiB. On the third message the process RSS reached 1.65 GiB, as freed spans are zeroed on reuse. Each parameter costs 17 wire bytes, so one 16 MiB message (the reassembly cap) can request terabytes. The Go runtime aborts the whole process when an allocation fails, and that takes down every listener, all five protocols, and the API with it.

It is the authenticated counterpart of the PRELOGIN amplification fixed in `52ea54f`.

## Proposal

1. In `readPLPValue` (`typeinfo.go:470-507`), never size the buffer from the declared total. Either let `append` grow it, or cap the initial capacity at the bytes actually left in the buffer: `min(total, len(buf)-pos)`.
2. While there, check that the sum of the chunks does not exceed a declared (known) total, and that a known total is not larger than what is left in `buf`, since a value cannot be longer than the message carrying it. Both are cheap and make a malformed value fail early.
3. `readValue` (`typeinfo.go:361`) is shared with the response-side token walk, so the fix covers both directions. No other caller pre-sizes from a wire length: `grep -n 'make(\[\]byte, 0,' internal/proxy/mssql/` to confirm.

## Tests

- `internal/proxy/mssql/typeinfo_test.go`, new `TestReadPLPValueDoesNotPresizeFromTheDeclaredTotal`: a PLP value declaring a total of 16 MiB − 1 with a single zero chunk returns an empty value whose `cap` is bounded by the input length. Fails before the fix (`cap` = 16 MiB − 1).
- `internal/proxy/mssql/rpc_test.go`, new `TestParseRPCManyMaxParamsStaysBounded`: build an RPC of a few hundred such parameters, measure `runtime.MemStats.TotalAlloc` before and after `parseRPC`, and require the growth to be a small multiple of the message size (say under 1 MiB for a 10 KiB message). Fails before the fix (hundreds of MiB to GiB).
- Positive control: a `varbinary(max)` parameter carrying real data in several chunks, with a known total and with the unknown-length marker, still decodes to the same bytes. The existing `typeinfo_test.go` and `rpc_test.go` cases still pass.
