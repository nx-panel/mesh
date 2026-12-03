# Headscale inside NX Mesh

NX Mesh runs no program but its own. Headscale is compiled in: its packages
are imported from the module `github.com/juanfont/headscale` (go.mod pins
the version), and the one package whose entry point cannot run inside
another program — `hscontrol` itself — is copied into
`internal/hscontrol` and trimmed. This file is the record of that copy:
what was taken, what was changed, and what to check again on a bump.

## The copy

- **From:** Headscale **v0.29.8**, `hscontrol/*.go` (tests left out).
- **Licence:** BSD-3-Clause; Headscale's `LICENSE` is kept beside the copy
  (`internal/hscontrol/LICENSE`) and its text is in `THIRD_PARTY_LICENSES`.
- **Kept as upstream wrote them, byte for byte:** `auth.go`, `handlers.go`,
  `metrics.go`, `noise.go`, `poll.go`, `realip.go`.
- **Left out:** `grpcv1.go` (the gRPC and REST API — NX Mesh reads and
  writes through `GetState()` in process), `oidc.go` (registration is by
  pre-auth key only), `tailsql.go`, `debug.go` (no debug listener),
  `platform_config.go` (the Apple and Windows configuration pages).
- **Rewritten:** `app.go`.

## What `app.go` changes

Upstream's `Serve()` cannot run inside another program: it installs
handlers for SIGHUP, SIGINT, SIGTERM and SIGQUIT, opens its own unix
socket, gRPC, HTTP and metrics listeners, and ends the process with
`log.Fatal` on several errors. The batcher, the scheduled tasks and the
ephemeral collector it starts live in unexported fields, so they cannot be
started from outside the package either. The copy:

- keeps `Headscale`, `NewHeadscale`, `scheduledTasks`, `securityHeaders`,
  `readOrCreatePrivateKey`, `Change`, `NoisePublicKey`, `GetState` and the
  request logger as upstream wrote them, except:
  - `NewHeadscale` makes no OIDC provider and no embedded DERP server;
  - `scheduledTasks` has no DERP map refresh (the map is fixed at start);
  - the `DERPServer` field is gone, and `stop` and `done` are added, for
    `Start` and `Stop`;
  - the `redirect` method is gone with the routes that used it;
- replaces `Serve()` with `Start(derpMap)` and `Stop()`: the batcher, the
  DERP map **as given — an empty one included** (upstream refuses one with
  `errEmptyInitialDERPMap`), the ephemeral collector, the extra
  records manager and the scheduled tasks; no listener, no signal, no
  `log.Fatal`;
- replaces `createRouter` / `HTTPHandler` with `Handler()`: `/ts2021`,
  `/key`, `/robots.txt`, `/register/{id}`, `/auth/{id}` and
  `/machine/ping-response` — no `/api`, Swagger, `/health` (NX Mesh's
  health is the addon kit's), `/version`, `/verify`, DERP, Apple or
  Windows pages, favicon or blank root;
- drops `getTLSSettings`, the gRPC interceptors, the unix socket helper,
  the test-only helpers, the ACME logger and the block-profiling knob
  (there is no debug listener to read a profile from).

## The DERP map NX Mesh gives it

`internal/mesh` passes either an empty map (`stun_port` 0) or one region
whose only node is `STUNOnly` and answered by `tailscale.com/net/stunserver`
in the same process. No relay is ever offered. Two things a reader of a
node's log will see, both expected:

- with no STUN, a node's tailscale stays in the state "Starting" until a
  peer has handshaken with it (Tailscale counts a live relay or a live peer
  as "Running"); the node's sing-box endpoint dials regardless;
- with the STUN entry, a node names that region as its home relay and
  logs that it has no relay nodes (`no non-STUNOnly nodes`); nothing is
  sent through it.

## A Headscale bump

1. Change the version in go.mod; `go mod tidy`.
2. Copy `hscontrol/*.go` (not tests) of the new tag over
   `internal/hscontrol`, then delete the files listed under "Left out".
3. Re-apply the `app.go` changes above to the new `app.go` (diff the old
   upstream `app.go` against ours to see them), and check that every file
   listed as "kept" still matches upstream.
4. `go test ./...` — the tailnet tests start two Tailscale nodes against it.
5. `scripts/licenses.sh`, and this file's version line.
