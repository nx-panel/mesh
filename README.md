# NX Mesh

The official open addon that runs [Headscale](https://github.com/juanfont/headscale)
for an [NX](https://nx-panel.org) fleet: one tailnet of your own that the
panel's `tailscale` endpoint joins every node to, with **direct links
between the nodes and no relay**. A node then reaches another by its
tailnet address — an outbound on one node to an inbound on another, with
the tailscale endpoint as its detour.

- **One program.** Headscale is compiled into NX Mesh; nothing else is
  installed or started ([UPSTREAM.md](UPSTREAM.md) says what was copied and
  changed).
- **No relay.** NX Mesh offers no DERP server. When `stun_port` is on, it
  answers STUN so a node whose public address is not on its network
  interface (1:1 NAT: AWS, Google Cloud, Azure, Oracle Cloud…) learns it;
  STUN carries no traffic.
- **The panel stays in charge.** Registered with the panel, NX Mesh makes
  one tailscale endpoint (`nx-mesh`) in the pool with its control URL and
  the fleet's key, keeps those two fields current, and leaves the rest of
  the endpoint to you. Add it to the templates whose nodes should join.
  A node you delete in the panel is removed from the tailnet once it has
  been offline for ten minutes, and so is a node's older device once the
  node has a newer one. NX Mesh needs panel 0.2.2 or later, which names
  each node's device after the node.
- **The fleet key** is reusable, tagged `tag:nx-node`, and never expires or
  changes on its own. A new key makes every node a new device with a new
  tailnet address, so it is a button you press, with a warning. The old
  key is expired at once.
- **The policy** is Headscale's (HuJSON), edited in the admin. The default
  lets `tag:nx-node` reach `tag:nx-node` on every port and nothing else.

Whether WireGuard over UDP gets through between two of your nodes depends
on the networks between them; NX Mesh does not judge it.

## Install

From the panel: **Services → Addons → Browse**, NX Mesh. Or by hand on a
Linux host, as root:

```sh
curl -fsSLO https://github.com/nx-panel/mesh/releases/latest/download/install.sh
sh install.sh --method docker \
  --opt public_url=https://mesh.example.com:8098 --opt https=panel \
  --opt admin_password='a long password' \
  --panel-url https://panel.example.com --claim-code <from the panel>
```

| Option | What it is |
| --- | --- |
| `public_url` | The address the nodes reach NX Mesh at — scheme, host and port, no path. It is the endpoint's control URL. |
| `https` | `panel` (a panel certificate, any port), `acme`, `acme-http`, `off` (plain HTTP, for your own proxy). A self-signed certificate is refused by the nodes' Tailscale. The panel's install form proposes `panel`; by hand, leaving it out is `off`. |
| `port` | TCP, 8098 by default. |
| `stun_port` | UDP, 3478 by default; `0` turns STUN off. The nodes ask for STUN at `public_url`'s host, so that name must reach this server itself; behind a CDN or another server's proxy, turn STUN off. |
| `base_path` | The admin's path; at the root only the paths a Tailscale client asks for answer. |
| `admin_username`, `admin_password` | The first admin, made at the first start; an install over the data an earlier one kept gives this password to the admin of that name (made when there is none) and ends every sign-in. It is not used after that, and may be deleted from the install's `.env`. `mesh admin reset-password` is the way back in: it asks for the password and resets the only admin, or the one `-user` names. In docker, `docker exec -it nx-mesh mesh admin reset-password`; installed by script, `cd /opt/nx-addons/mesh && sudo -u nx-mesh bin/mesh admin reset-password -data data`. |
| `trusted_proxies`, `listen` | For a reverse proxy in front of NX Mesh. `listen` binds the TCP port only: STUN answers on every interface, since a proxy carries no UDP. |

Open the ports to the nodes: the TCP port, and the STUN port over UDP.

## Build and test

```sh
go test ./...            # two Tailscale nodes against Headscale in process
go vet ./... && golangci-lint run
scripts/licenses.sh      # THIRD_PARTY_LICENSES, refused for a licence GPL-3.0 cannot carry
docker compose up -d --build   # the local stack (see docker-compose.yml)
```

## Licence

NX Mesh is free software under the [GNU General Public License v3.0](LICENSE).
Headscale is BSD-3-Clause ([internal/hscontrol/LICENSE](internal/hscontrol/LICENSE));
every module compiled in is listed with its licence in
[THIRD_PARTY_LICENSES](THIRD_PARTY_LICENSES). NX Mesh is built on Headscale;
it is not made or endorsed by the Headscale project or by Tailscale Inc.
