---
model: opus
effort: medium
pr: batch
automerge: false
---

# Pooled SSH bastion clients and Kubernetes tunnels ignore edits to their server row

## Problem

Found by the security scan of 2026-11-30 (finding M1). Severity: Medium. An admin's edit to a tunnel row is the trigger, but the effect is a security control silently not applying: whoever was behind the old configuration (a leaked token, a decommissioned bastion, an interceptor the old trust setting let through) keeps being used.

`shared.Dialer` pools one `*ssh.Client` per bastion uid and one `*upstream.KubernetesTunnel` per cluster uid (`internal/proxy/shared/dial.go:55-60`, process-wide `defaultDialer` at `:72`). The pooled entry is built once from the row (`kubernetesTunnelFor`, `dial.go:204-283`; `sshClientFor`, `dial.go:386+`) and is only dropped when a dial through it fails (`drop`, `dial.go:373-382`). Nothing drops it when the row changes. `PUT /servers/{uid}` (`handleUpdateDatabase`, `internal/api/servers.go:492`) never reaches the dialer, and in a multi-replica deployment it could not reach the other replicas' dialers anyway.

So after an admin edits a tunnel row, every new session keeps using the old configuration until the process restarts:

- **Kubernetes**: a rotated ServiceAccount token, a replaced `k8s_ca_cert`, `k8s_reset_learned_ca_cert`, or switching `k8s_insecure_skip_tls_verify` off. Each session's port-forward opens a new TLS connection with the *old* token and the *old* trust settings, so an admin who tightens TLS verification after a suspected interception still sends the token through the untrusted path. Once the old token is revoked server-side, the 401 is classified permanent (`upstream.IsPermanentError`, `dial.go:174-181`), so the dead tunnel is never dropped. The tunnel is down until a restart.
- **SSH**: a new bastion host, port, key or pinned host key. The pooled client stays connected to the old bastion, and every database session behind it (target credentials included) keeps transiting the old machine for as long as it answers.

The connectivity check builds its own dialer (`internal/proxy/conncheck/conncheck.go:219`), so it reports the new configuration as working while the proxies still use the old one. `website/docs/features/ssh-tunnels.md:101` documents the pooling but not this.

## Proposal

1. Key a pool entry on the row it was built from: store the via row's `updated_at` (`internal/store/models.go`, servers model) on the pooled entry. On each dial, re-read the via row (`resolver.GetServerByUID`, already used on a pool miss) and rebuild the entry if `updated_at` differs. This works across replicas with no signalling. If a PK read per dial is too costly, cache it for a few seconds, but no longer than `cache.AuthCache`'s TTL.
2. On rebuild, close the old SSH client only after sessions already open on it have finished, or document that an edit ends them. The rule in `CLAUDE.md` is "sessions already open stay on the upstream they dialed", so prefer letting them drain: drop the entry from the map without closing, and close it once its last channel ends.
3. A Kubernetes tunnel that fails with a permanent auth error (401/403) from the API server should also re-read its row once before failing, so a token rotated *and* revoked recovers without a restart.
4. Add a sentence to `website/docs/features/ssh-tunnels.md` and `docs/kubernetes.md`: an edit takes effect on the next session.

## Tests

- `internal/proxy/shared/dial_test.go`: a fake resolver returns a cluster row; dial once; change the row's token, CA and `updated_at`; dial again. The second tunnel must be built from the new row. This fails today, because the pooled tunnel is returned.
- Same for an SSH bastion row: a host change must produce a new client (use the existing in-process SSH test server, if there is one).
- Positive control: dialing twice with an unchanged row reuses the pooled entry (no second handshake).
- A 401 from the fake API server on a pooled tunnel, with a row whose token changed since, leads to one rebuild with the new token.

## To verify

- Whether `servers.updated_at` is bumped by every `UpdateServer` path (including `k8s_reset_learned_ca_cert`, and the TOFU pin writes `learnKubernetesCACert` / the SSH host-key pin make, which must not themselves force a rebuild loop).
