---
sidebar_position: 7
title: "📥 Migrate to LXC"
---

# Migrating a host-installed Ludus server into an LXC

The normal installer detects a legacy host installation and starts the LXC
migration instead of running the old in-place server update. Do **not** run the
LXC server binary with `--update` on the old host: it refuses that operation
before stopping services. After migration, ordinary updates run inside the LXC.
Those later updates replace `ansible/server-config.yml` with the release defaults,
back up the old file, and warn if its contents differ. See
[Server configuration defaults](./updating.md#server-configuration-defaults)
for restoring customizations.

## Before migration

- Back up the Proxmox host and Ludus data. The installer stages the LXC while the
  existing API and WireGuard service remain available, then performs a short
  final state transfer.
- Use the installer and signed appliance from the same LXC release. For a local
  development archive, follow the build and verification instructions in
  `DEVELOPERS.md`; do not substitute an older public installer.
- Finish template builds and range deployments first. Migration refuses to
  interrupt running Ansible or Packer workers.
- Migration uses the host's `conntrack` package to discard stale WireGuard
  connection mappings without flushing unrelated connections. The online
  installer adds it when missing; install it before an air-gapped migration.
- Apply or discard pending Proxmox SDN changes before starting. Migration must
  not apply unrelated network edits.
- Remove or correct symbolic links in the Ludus files (`/opt/ludus` and the
  `ludus` user's SSH and Git credentials) that loop, point to a missing target,
  or point outside their directory. Preflight lists every such link before the
  host changes. For example, a role added from a local directory can contain an
  `.ansible/roles/<role>` link that points back to itself.
- ISO images (`*.iso` files) under `/opt/ludus` are not migrated, and neither
  are the binaries and payloads kept in `/opt/ludus/previous-versions`. Copy any
  ISO a role or template still needs into the same path inside the LXC after
  migration. The state is staged uncompressed on disk: allow free space for
  twice the remaining Ludus files in `/var/lib/ludus-migration` on the host,
  and three times inside the LXC's root filesystem.

The automated same-host path supports a **single-node Proxmox installation** or a
**healthy, quorate Proxmox cluster** with an existing VXLAN Ludus SDN zone. The
legacy IPv4 NAT address must be `192.0.2.254/24` on `vmbr1000` or `ludusnat`, owned
by the host running Ludus. All cluster nodes must be online and reachable through
Proxmox's trusted root SSH configuration. Migration preserves the zone, peers,
MTU, and existing VNI tags; it does not move workload disks or VM ownership.
Incompatible SDN zones, custom NAT VLANs, WireGuard hooks, and unsupported
credential references are rejected during preflight rather than bypassed.

The replacement host gateway, `192.0.2.49`, must be unused. Preflight checks for
live ARP ownership on every participating node, including peers without an IPv4
address on the NAT bridge. Stale neighbor-cache entries from a rolled-back
attempt do not prevent a safe retry.

Nothing on the host changes until you confirm. The installer's review page
lists every change the migration will make to the host and cluster, in order:
the management bridge, API token, SDN zone and VNets, NAT gateway, iptables
forwarding and masquerade rules, range VM NIC moves, services stopped and
disabled, and the boot-time forwarding service. Choose **Migrate** to start.
With `--no-prompt`, the installer prints the same list and starts.

If Enterprise is installed, the installer downloads the latest Enterprise
package with the server's license key and extracts it root-owned into
`/opt/ludus/plugins/ludus-enterprise/`. If the server also has the Anti-Sandbox
plugin, its package is downloaded and installed the same way. Both are installed
as licensed plugins, exactly as if installed from the official plugin catalog:
the license gates them, and Anti-Sandbox can be updated or uninstalled from
**Resources → Plugins**. Beta Ludus versions may select beta plugin packages;
other versions use stable packages only. The legacy host's shared libraries are
not copied into the new runtime.

For an offline migration, supply the matching target-release Enterprise package
ZIP (`ludus-enterprise_<version>.zip`) with `--enterprise-plugin`; online, that
option replaces the download. If the Anti-Sandbox package cannot be downloaded,
the migration continues with a warning; install it afterwards from
**Resources → Plugins → Add plugin → Official**.

The LXC is a new machine for the license. Once the migration is committed, the
installer releases the host's license activation and restarts the LXC's Ludus
services, so a license limited to one machine activates the LXC without manual
steps. A license file (`license.lic`) needs no activation. Offline, or if the
license server cannot be reached, the installer prints the host's machine
fingerprint to deactivate for the license, and the command that restarts the
LXC's services afterwards.

## Migrate on the existing Proxmox host

Run the normal installer on the existing Proxmox host:

```bash
curl --proto '=https' --tlsv1.2 -sSf https://ludus.cloud/install | bash
```

The thin online bootstrap installs the client, then offers the native
`ludus-installer` on supported Proxmox hosts, requesting `sudo` if needed.
The native engine detects the legacy server and selects migration. Its
Bubble Tea/Lip Gloss/Huh UI shows the license followed by the settings form.
For unattended automation, `--no-prompt` bypasses both dialogs; detection still
selects migration. `--migrate-host` remains available explicitly. Use
`--server-only` with the bootstrap to skip client installation; the bootstrap
consumes that flag before handing off. The settings form starts with the
existing server's license key; `--license` or a key entered in the form
replaces it.

Use `--version` to select a release, and the normal installer options to choose
an unused `--vmid`, container storage, or a local `--template-file`.
`ludus-installer --build-version` prints the executable's own build version.
State utilities and migration belong to the root `ludus-installer/` Go module;
runtime bootstrap and updates remain in `ludus-server`.

Preflight reads each VM's configuration through Proxmox, which takes about a
second per VM on large installations. `--skip-checks` (`SKIP_CHECKS=1`) skips two
of these checks: comparing each range VM with its Proxmox pool, and confirming
that running VMs are attached to the bridges in their configuration. Router
names then come from the Ludus database. The installer still reads every VM's
network configuration, because that decides which NICs move to the SDN VNets,
and it still confirms each NIC move.

Omit `--bridge`, `--ip`, and `--gw` to create a private management bridge
automatically. Alternatively, supply all three with an unused static address.
The private management address is separate from the existing client endpoint;
clients do not need a new server address.

WireGuard UDP forwarding is enabled by default and persists across host reboots.
Disable it in the form or pass `--no-wg-forward` (`NO_WG_FORWARD=1`) if you manage
that forwarding separately. Upstream routers still need their
own forwarding configuration.

The installer:

1. Validates the existing installation and saves reversible per-node network,
   firewall, service, and VM NIC state under `/var/lib/ludus-migration/upgrade.*`.
2. Downloads, creates, and configures the candidate LXC while the 2.x API and
   WireGuard service remain available. Private management-network forwarding is
   enabled before bootstrap so the candidate can reach every Proxmox node, without
   redirecting the existing public endpoints.
3. Creates a consistent online database snapshot and imports a versioned,
   integrity-checked state archive into the staged LXC while 2.x remains live.
   It preserves the database, user/range files, encryption settings, supported
   service secrets, private-source credentials, TLS material, WireGuard keys and
   peers, and administrator-owned `ansible/server-config.yml` defaults. Legacy
   executables and playbooks are not imported. Static files are fingerprinted so
   a concurrent configuration change aborts instead of being lost.
4. Redirects new API connections to a byte relay, stops the old API, and copies
   only the final database, WireGuard state, and DHCP leases. Requests accepted
   during this short transfer wait for the new service and retain end-to-end TLS
   with the original certificate.
   Both snapshots use the source's configured `data_directory`, including a
   custom path; only the destination is normalized to `/opt/ludus/db`.
5. Moves existing VM NICs to the appropriate SDN VNets without cloning or
   renumbering VMs. It preserves MAC addresses and range VLANs, and converts
   the legacy NAT NIC's native VLAN 1 to the untagged NAT VNet.
   Legacy host route-hook blocks for migrated ranges are retired on every node
   so a later network reload cannot override the LXC routing plan. Unrelated
   hook content is retained, and rollback restores the original files and modes.
6. Preserves `192.0.2.254` inside the container for existing routers' gateway
   and DNS settings. The Proxmox-side NAT gateway moves to `192.0.2.49`.
   In a cluster, `.49` exists only on the original Ludus host, not every VXLAN
   peer. The candidate's NAT interface remains disconnected until cutover removes
   the host's `.254`, preventing duplicate gateway ownership.
   Existing ranges retain their original router template and VM name rather
   than adopting the new-install Debian 13 default.
7. Starts the unchanged WireGuard identity in the LXC and switches forwarding
   before stopping the old listener. It resets only the old connection mappings.
   Existing peers re-handshake automatically without new keys, profiles, or
   endpoints.
8. Forwards the old host's API endpoint to the LXC after it is healthy.
9. Checks both services and the original API endpoint before committing.
   Failures before commit trigger automatic host/network rollback.

The admin API remains localhost-only **inside the LXC** unless it was explicitly
exposed before migration. Run local administrative operations through
`pct exec VMID -- ...`; the old host's localhost admin endpoint is not retained
by default. An explicitly exposed admin endpoint is forwarded.

Migrated configuration includes `host_managed_network: true`. Keep this setting:
bootstrap and later deployments must reuse the preserved NAT/VXLAN topology
instead of retagging live networks or recreating a cluster-wide subnet gateway.

## Verify and recover

Confirm that your existing API key still works at the original server address,
your unchanged WireGuard client remains connected, and existing range VMs are
reachable. The endpoint and client configuration do not change. WireGuard may
pause traffic briefly while peers perform their normal automatic re-handshake;
no user action or configuration regeneration is required.

Check `/opt/ludus/install/install.log` inside the LXC for bootstrap failures.
Retain the migration directory and backup until validation is complete; the
committed forwarding service uses the saved network metadata.

If automatic rollback reports an error, rerun the journal-staged native
executable as root:

```bash
/var/lib/ludus-migration/upgrade.XXXXXXXX/ludus-installer \
  --migration-rollback /var/lib/ludus-migration/upgrade.XXXXXXXX
```

Replace `upgrade.XXXXXXXX` with the directory reported by your migration.
Rollback stops the migration-owned candidate and disables its autostart before
restoring host services and per-node network state, including failures during
initial bootstrap or state import. It retains the candidate disk for diagnosis.
If stopping or disabling the candidate fails, rollback reports the failure instead
of restoring competing services. Retry with an unused VMID; existing containers
and API tokens are not overwritten. Do not roll back a committed migration after
users have changed data in the LXC without first reconciling those changes.

Rollback requires the candidate's saved ownership marker to match before it
stops or disables the container. Do not edit that marker or reuse the candidate
VMID for another workload while recovery metadata is retained.

## Importing onto another host

`--import-db` accepts the versioned state archive produced by this release's
`ludus-installer --export-state PATH`, with the old Ludus services stopped. A raw
tarball containing only `db`, `config.yml`, and `/etc/wireguard` is no longer a
supported migration archive.
The native installer also owns `--export-state-live`, `--import-state`, and
`--migration-info`; these are not `ludus-server` flags.

State import does not move VM disks or perform the old host's network cutover.
Plan those operations and preserve the external WireGuard endpoint separately;
use `--migrate-host` for the automated same-host upgrade described above.
