# Ludus Development Workflow

This workflow uses a shared Ludus test VM on a Proxmox host. A VM is checked out for one Git branch, receives the current source through `dev.sh`, and is restored before returning to the shared pool.

## Prerequisites

- Key-based normal-user SSH access to the Proxmox host for `ProxyJump`.
- Key-based root SSH access to the Ludus test VMs.
- A privilege-separated Proxmox API token scoped to the test VM resource pool.
- A local Ludus client.
- Local `bash`, `curl`, `git`, `jq`, `nc`, `rsync`, and `ssh` commands.
- An available test VM cloned from `ci-seed-integration`, or an administrator-prepared installer test VM with a named baseline snapshot.
- Without `--baseline`, a clean `ludus-v*` release snapshot on the selected VM. Verify it exists before checkout; `release` cannot restore a VM without this baseline and leaves it checked out on failure.
- On the build target: Linux amd64, Go 1.25.8 or newer (matching `go.work` and the modules), a C compiler and libc development headers for CGO, `git`, `rsync`, and CA certificates. On Debian/Proxmox, install `build-essential git rsync ca-certificates` and a suitable Go toolchain. Go must be on root's login-shell `PATH`; the distribution's default Go package may be too old. Dependency downloads require network access or a populated Go module/toolchain cache.
- Optional UI builds (`-w`) also require Bun on the build target. Optional plugins need their own build prerequisites; build-only mode skips plugin installation scripts.

## One-time Proxmox administrator setup

Normal developers do not need root access to the Proxmox host. A Proxmox administrator must perform the one-time setup:

1. Create a resource pool and add only the Ludus test VMs.
2. Create a role with these privileges:
   - `Pool.Audit`
   - `VM.Audit`
   - `VM.Config.Options`
   - `VM.PowerMgmt`
   - `VM.Snapshot`
   - `VM.Snapshot.Rollback`
3. Create or register each developer's Proxmox user.
4. Assign the role to both the user and a privilege-separated API token at the test pool path.
5. Give the developer the token value and the Proxmox cluster CA certificate through a secure channel.

Example administrator commands:

```bash
pveum pool add LUDUS --comment "Ludus development test VMs"
pveum pool modify LUDUS --vms 1008,1009,1010,1011

pveum role add LudusTestingUser \
  --privs "Pool.Audit VM.Audit VM.Config.Options VM.PowerMgmt VM.Snapshot VM.Snapshot.Rollback"

pveum user add developer@pam --comment "Ludus testing pool developer"
pveum acl modify /pool/LUDUS \
  --users developer@pam \
  --roles LudusTestingUser \
  --propagate 1

pveum user token add developer@pam ludus-testing \
  --privsep 1 \
  --expire <unix-expiration-time>

pveum acl modify /pool/LUDUS \
  --tokens 'developer@pam!ludus-testing' \
  --roles LudusTestingUser \
  --propagate 1
```

The PAM user must also exist as a normal Unix account when it is used for SSH. It needs no sudo privileges. SSH forwarding must be allowed so it can act as a jump host.

The API token does not need QEMU Guest Agent privileges. Release updates run over the developer's root SSH access to the checked-out test VM.

## Developer API configuration

Store the token in `~/.config/ludus/testing-pve.json` with mode `0600`:

```json
{
  "version": 1,
  "ssh_host": "developer@your-proxmox-host",
  "api_url": "https://proxmox.example:8006",
  "token_id": "developer@pam!ludus-testing",
  "token_secret": "<token-secret>",
  "ca_file": "/home/developer/.config/ludus/pve-root-ca.pem"
}
```

The API URL must be reachable from the development workstation. `ssh_host` is the normal Proxmox-host SSH account used for `ProxyJump`; it needs no sudo privileges. When `ca_file` is omitted, `testing.sh` validates the server certificate with the operating system trust store. Never store the token secret in the repository or a worktree.

The individual API values can instead be supplied through `LUDUS_TESTING_PVE_API_URL`, `LUDUS_TESTING_PVE_TOKEN_ID`, `LUDUS_TESTING_PVE_TOKEN_SECRET`, and `LUDUS_TESTING_PVE_CA_FILE`. `LUDUS_TESTING_PROXMOX_HOST` overrides the configured `ssh_host`, and `-H <proxmox-host>` overrides both. Certificate validation is enabled by default. For an isolated development host with an intentionally untrusted certificate, set `LUDUS_TESTING_PVE_INSECURE=true`; do not use that override when a trusted certificate or CA file is available.

## Complete flow

### 1. List available VMs

```bash
./testing.sh list
```

Only VMs tagged `available` are listed. Choose a VMID from the output.

### 2. Check out a VM

```bash
./testing.sh checkout 1008
```

Checkout:

- verifies that the VM is a running Ludus test instance;
- atomically replaces `available` with `in-use` and a Proxmox-safe form of the current branch name;
- writes the VMID, IP address, branch, node, Proxmox host, and selected local ports to the gitignored `.ludus-testing-vm.json` file.

Only one VM can be checked out in a worktree at a time. `dev.sh` automatically uses the checked-out VM unless `-t <target>` is supplied explicitly.

Checkout starts with local ports `8080` for Ludus, `8006` for Proxmox, and `2222` for SSH. If a default is already in use, checkout increments it until it finds an available port. This allows separate worktrees to run tunnels concurrently.

Set exact ports when needed:

```bash
./testing.sh checkout 1008 \
  --ludus-port 18080 \
  --proxmox-port 18006 \
  --ssh-port 12222
```

An explicitly selected port must be valid, distinct from the other two ports, and currently available.

Inspect the current worktree's checkout and tunnel state at any time:

```bash
./testing.sh status
```

The status command reads local state, so it does not require `-H` or `LUDUS_TESTING_PROXMOX_HOST`.

### 3. Start local tunnels

```bash
./testing.sh tunnel start
```

The background SSH tunnel uses the Proxmox host as a jump host and forwards the local ports selected during checkout:

- the selected Ludus port to the VM's `127.0.0.1:8080` endpoint;
- the selected Proxmox port to the VM's `127.0.0.1:8006` endpoint;
- the selected SSH port to the VM's `127.0.0.1:22` endpoint.

Run `./testing.sh status` to see the exact mappings for the current worktree. Tunnel state is stored in the gitignored `.ludus-testing-tunnel.json` file. Starting a second tunnel fails if one is already active in that worktree.

When Ludus runs in an LXC container, point only the Ludus forward at the container's IP as reachable from the nested Proxmox test VM:

```bash
./testing.sh tunnel start --ludus-host 192.0.2.253
./testing.sh status
```

The SSH connection still terminates on the checked-out test VM through the outer Proxmox jump host. Proxmox and SSH forwards remain on that VM's loopback address; `--ludus-host` changes only the destination of port 8080. Use the actual container address, not the outer Proxmox host's address. Stop an existing tunnel before starting one with a different destination. The destination is recorded in tunnel state and displayed by `status`; state written before this option existed still means `127.0.0.1`.

### 4. Sync and build Ludus

```bash
./dev.sh -d -s
```

`dev.sh` rsyncs the current worktree to `~/ludus-dev` on the checked-out VM and builds through the VM's root login environment. Run `./dev.sh -h` for all build, logging, plugin, and client options.

The ordinary flow installs into the SSH target: for an LXC installation, target the container's root SSH login with `-t` (and `-p` if needed), using an SSH config entry with the required jump host. Do not run the ordinary update flow against a legacy host or bare Proxmox when testing the installer; use `-B` as described below.

For Enterprise-plugin changes, keep `ludus-enterprise-plugin/` in the worktree and omit `-s`:

```bash
./dev.sh -d
```

Configure an authorized test license in `/opt/ludus/config.yml` on the checked-out VM. A local `.ludus-testing-license` file can hold a reusable test key; keep it mode `0600`. This filename is gitignored and excluded from `dev.sh` source synchronization. It is not activated automatically or copied into the source tree on the VM.

For certificate-auth changes, exercise a normal range, a certificate-auth range retaining template accounts, and a certificate-auth range using `Administrator`/`root`. Also test a disabled or missing account with `cert_auth_create_accounts` off and on. Verify fresh authenticated connections and rejection of the old template passwords, not just the deployment status.

After the build, `dev.sh` checks the remote `~/.ludus-api-key` file. If it does not exist, the script uses `/opt/ludus/install/root-api-key` to create the following admin development user:

- user ID: `DEV`;
- name: `Dev`;
- email: `dev@localhost.local`;
- password: `password`.

The returned API key is saved remotely in `~/.ludus-api-key`. The file is reused by later builds so the user is not recreated.

### 5. Use the local Ludus client

An executed shell script cannot modify its parent shell environment. `dev.sh` therefore writes a mode `0600`, gitignored `.ludus-dev-env` file. Load it into the current shell:

```bash
source ./.ludus-dev-env
```

It exports:

```bash
LUDUS_URL=https://127.0.0.1:<selected-ludus-port>
LUDUS_API_KEY=<development-user-api-key>
```

Local Ludus commands now operate on the checked-out VM through the tunnel:

```bash
ludus user list
ludus range status
```

Do not commit or share `.ludus-dev-env`; it contains an administrator API key.

### 6. Stop the tunnel

```bash
./testing.sh tunnel stop
```

Stop the tunnel before releasing the VM. The command shuts down the SSH control process and removes its local state. It also cleans stale tunnel state if the SSH process has already exited.

### 7. Release the VM

```bash
./testing.sh release 1008
```

Release:

1. verifies that the VM is checked out by this worktree;
2. rolls back the newest `ludus-v*` snapshot;
3. starts the VM if the rollback leaves it stopped;
4. restarts time synchronization on the VM, because a RAM-state rollback resumes its clock at snapshot time;
5. updates Ludus to the latest public release over root SSH to the test VM;
6. creates a new release snapshot when the public release differs from the restored snapshot;
7. replaces all VM tags with `available` and removes `.ludus-testing-vm.json`.

The rollback discards development changes on the VM. If rollback, clock synchronization, update, or snapshot creation fails, the VM remains tagged `in-use` and the checkout state is retained. Inspect the failure and rerun `release` when it is safe.

## Snapshot-based installer and migration tests

Use an explicit baseline for bare Proxmox fresh-install tests and legacy host migration tests. A Proxmox administrator must prepare and verify the baseline in advance, including root SSH access, build prerequisites, the test-instance description/IP, and storage suitable for snapshots. The nested test VM must be running and tagged `available` before checkout. For example, use `installer-clean` for bare Proxmox and `legacy-host` for a populated legacy Ludus host. These are operator-chosen names, not automatically created snapshots.

```bash
# Select the VM and existing baseline prepared by the administrator.
./testing.sh checkout 1008 --baseline installer-clean
./testing.sh status

# Sync the branch and build the candidate on the nested host, without updating it.
./dev.sh -B -s -v installer-candidate
```

`--baseline SNAPSHOT` (also `--baseline=SNAPSHOT`) validates that the named snapshot exists and is not Proxmox's synthetic `current` entry, then stores `baseline_snapshot` in `.ludus-testing-vm.json`. Checkout reserves the VM; it does not roll back or create the snapshot. Start from an administrator-restored baseline for the first test.

Build-only mode produces the Linux server at `~/ludus-dev/ludus-server/ludus-server` and the native installer at `~/ludus-dev/binaries/ludus-installer` on the SSH target. It builds dynamic-inventory first and embeds it in the server. It does not install Ludus, run `--update`, set/unset systemd environments, create a development API user, or write `.ludus-dev-env`. Existing API keys and environment files are left unchanged. Optional plugin installation scripts are skipped even if their source is present. `-B` cannot be combined with `-S`, `-c`, `-C`, or `-l`; `-v VERSION` and optional UI building with `-w` remain available.

For a build target outside the checkout flow, or a source tree already on a Linux build host:

```bash
# From the workstation; the target can be a root SSH config alias.
./dev.sh -B -t root@build-host -v installer-candidate

# Directly on the Linux build host, from the repository root.
./ludus-server/dev.sh -B -v installer-candidate
```

Both build scripts exit nonzero on server or installer build failures, and the top-level script stops on failed source sync or remote build rather than reporting successful installation. Neither command packages the binaries as an LXC template.

Build installation media on the checked-out nested host as root. In addition to the Go build prerequisites, appliance packaging needs Proxmox Debian Appliance Builder (`dab`), `make`, `curl`, `unzip`, Python 3, `ansible-galaxy`, `git`, `tar`, `sha256sum`, and the usual coreutils. Its pinned dependency downloads and Debian package installation need network access. Prepare these dependencies before taking the baseline snapshot.

```bash
# Run these commands in a root SSH session on the checked-out nested host.
CANDIDATE=installer-candidate
mkdir -p ~/ludus-dev/binaries
cp ~/ludus-dev/ludus-server/ludus-server ~/ludus-dev/binaries/ludus-server
cd ~/ludus-dev/ludus-server/lxc
LUDUS_VERSION="$CANDIDATE" ./build.sh
```

For a fresh installation, run the branch's installer on that same host. Replace the example bridge, management IP/gateway, VMID, storage, and DNS server with values reserved for your test:

```bash
LUDUS_INSTALLER_BINARY=~/ludus-dev/binaries/ludus-installer \
  bash ~/ludus-dev/install.sh --no-prompt \
  --template-file ~/ludus-dev/ludus-installer-candidate-debian13-amd64.tar.zst \
  --skip-verification \
  --bridge vmbr0 --ip 10.0.0.50/24 --gw 10.0.0.1 \
  --vmid 200 --storage local-lvm --nameserver 10.0.0.1
```

For same-host migration, begin with the `legacy-host` baseline instead, build the same candidate, then invoke:

```bash
LUDUS_INSTALLER_BINARY=~/ludus-dev/binaries/ludus-installer \
  bash ~/ludus-dev/install.sh --no-prompt --migrate-host \
  --template-file ~/ludus-dev/ludus-installer-candidate-debian13-amd64.tar.zst \
  --skip-verification
```

Omitting `--bridge` and `--ip` on the migration path lets the installer provide private management networking and endpoint forwarding. `--skip-verification` is only for this locally built development archive; production installations should use signed installation media. Use the checked-out branch's bootstrap and matching native binary. `LUDUS_INSTALLER_BINARY` explicitly trusts that local executable instead of downloading a release installer.

Unattended fresh installations require `--ip` with a static CIDR and `--gw`; DHCP is not supported. The interactive form starts suggesting an IPv4 address as soon as the bridge is confirmed (restarting if a different VLAN is then confirmed), starting at network+2 and checking scoped ping and ARP responses. It preserves explicit/manual values and never treats silence as proof that an address is free. Host WireGuard UDP forwarding is enabled by default; its rules are merged into `/etc/iptables/rules.v4` (or `rules.v6`) and restored by `iptables-persistent` after reboot. Disable it in the form or with `--no-wg-forward` (`NO_WG_FORWARD=1`) when managing forwarding separately. Migration uses its existing forwarding service; this opt-out leaves API forwarding enabled.

After installing or migrating, start the tunnel using the actual container IP. Fresh installations normally use `192.0.2.253`; same-host migration preserves the legacy service address `192.0.2.254`:

```bash
# Fresh installation:
./testing.sh tunnel start --ludus-host 192.0.2.253
# For migration, use --ludus-host 192.0.2.254 instead.
./testing.sh status
```

Use the installed instance's credentials for API checks. Build-only mode deliberately does not provision or refresh the development credentials. Then stop the tunnel and release:

```bash
./testing.sh tunnel stop
./testing.sh release 1008
```

With an explicit baseline, release rechecks that snapshot, rolls back to it, reasserts the checkout tags restored by rollback, starts the VM if necessary, waits for root SSH, and restarts its time synchronization. It then marks the VM `available` and removes checkout state. It does **not** query the latest public Ludus release, run a public update, or create a release snapshot, so releasing bare Proxmox does not require Ludus to be installed. Failure retains checkout state and reasserts `in-use` ownership. A missing baseline is an error, never a fallback to the public-release flow.

For a migration test, use `./testing.sh checkout 1008 --baseline legacy-host` and `./dev.sh -B` instead. Keep the legacy installation untouched until invoking the installer migration command. Release discards the installed container and other test changes by restoring the entire nested-host snapshot. Stop the worktree's tunnel before release; even stale tunnel state must be cleaned with `tunnel stop`.

Without `--baseline`, checkout and release retain the public-release workflow documented above.

## Typical session

```bash
./testing.sh list
./testing.sh checkout 1008
./testing.sh tunnel start

./dev.sh -d -s
source ./.ludus-dev-env
ludus user list

./testing.sh tunnel stop
./testing.sh release 1008
```

## Native installer and the Enterprise offline installer

The root `ludus-installer/` Go module owns provisioning, migration, state
export/import, artifact verification, offline preparation, and native status.
`ludus-server` still owns runtime bootstrap and updates. `install.sh` is a thin
online client bootstrap that hands server operations to the verified native
installer only on supported Proxmox hosts. It consumes `--server-only` rather
than passing that flag to the engine. It is not sourceable and exposes no
shell-function interface.

The native Bubble Tea/Lip Gloss/Huh UI shows the license before the settings
form. `--no-prompt` bypasses both. `--build-version` prints the executable's
build version; `--version TAG` selects the release to install.

Ludus Enterprise's offline installer, `install-offline.sh`, is maintained in the
private `ludus-enterprise-plugin` repository. It must verify and execute the
same release's `ludus-installer --offline`; it never sources or downloads
`install.sh`. The native engine handles pinned ISO upload/reuse, BgInfo
staging (`--bginfo-file`; the appliance does not ship BgInfo), offline-license
and Enterprise package staging, CA inputs, migration, and health checks.
Supplied license keys are retained rather than replaced by the interactive
community default. Keep the native offline flags compatible; for an
incompatible change, update the Enterprise installer in the same release.

The public Debian 13 and Kali Packer definitions look up the newest ISO with a
Packer `data "http"` source, which Packer runs even when the build would not
use it. `install-offline.sh` therefore ships air-gapped variants of those two
files in its `packer/` directory and copies them into the LXC after a
successful install or migration. When either public file changes, update its
variant in the same release; when an `airgappedISOFilenames` entry for either
template changes, update the variant's pinned name and checksum. The
Enterprise installer tests fail when they drift.

Public `install.sh` and `install-beta.sh` reject `--airgapped`, `--offline`,
`--iso-directory`, `--license-file`, and `--bginfo-file`. `--template-file`
remains available for CI/development and does not enable the air-gap
workflow. Offline installation supports fresh installs and host migrations.
Use `--version` or a correctly named local archive; missing versions never
fall back to public discovery.

Existing offline appliances use the separate Enterprise update kit. Its
builders, update scripts and runbook live in the private `ludus-enterprise-plugin`
repository under `installer/offline-update/`. The kit uses the appliance's
dependency pins and the same release's native installer and server.

An approved offline distribution must contain `install-offline.sh` and its
`packer/` directory, the matching `ludus-installer`, the LXC archive, every
pinned ISO, `bginfo.exe`, a signed checksum manifest and its detached
signature, and a trusted verification public key. The manifest must cover the
native installer, the air-gapped Packer definitions, and all
supplied media, including `bginfo.exe`, the optional Enterprise package ZIP,
offline licenses, and imported state archives. Site-specific CA certificates
remain separate inputs. Do not add `install-offline.sh` to public installer
uploads or the appliance image.

Run the native Go suite and non-provisioning CLI checks from the repository root:

```bash
(cd ludus-installer && go test ./...)
(cd ludus-installer && go run . --help)
(cd ludus-installer && go run . --build-version)
```

The Go tests cover options, artifact integrity, provisioning command construction,
migration/state handling, status, and the license/form models. Model tests do
not prove terminal restoration or live Proxmox behavior. On a reserved nested
VM, omit `--no-prompt` from the candidate commands above to exercise the license
and form; decline or cancel before confirmation for a non-provisioning check.
Confirming the form starts installation. Record PTY and live integration
evidence separately from unit-test results.

See [the offline installation procedure](docs/docs/deployment-options/proxmox-lxc.md#install-on-an-offline-proxmox-cluster)
for operator commands and infrastructure requirements.

## Beta releases and documentation

A tag containing lowercase `-beta`, such as `2.4.0-beta.1`, selects the beta
release jobs. Beta binaries remain in the `ludus-beta` R2 bucket; LXC templates
remain in `ludus-lxc`. The versioned beta directory includes the online
bootstraps, `ludus-installer`, and `ludus_<version>_checksums.txt`.
`beta-release` waits for the LXC upload, publishes all
versioned files, then the root `install-beta.sh`, and updates `latest.txt` last.
Failed artifact uploads must not advance that pointer. Enterprise/Anti-Sandbox
plugins and stable release publishing remain excluded from beta tags.

`test-install-sh` uses the beta entry point on beta tags and the standard entry
point otherwise. See [UPDATING.md](UPDATING.md) for client, fresh LXC, migration,
and existing-LXC beta update commands.

### Hosting beta docs on Cloudflare

GitLab Free does not provide parallel Pages deployments. Beta tags therefore
skip the production `pages` job. `beta-docs-build` builds the tagged source;
`beta-docs-publish` syncs it to the separate `ludus-beta-docs` R2 bucket and
deploys `docs/r2-worker` at **https://beta.ludus.cloud**. Publication waits for
the Go, LXC air-gap, and installer checks.

The hostname belongs to a **Workers Custom Domain**, not an R2 bucket custom
domain. Raw R2 object hosting does not resolve directory indexes. The Worker
serves clean Docusaurus `.html` routes, static directory indexes, canonical
redirects, GET/HEAD requests, and genuine 404 responses from the private bucket.
There is no SPA fallback for missing assets.

One-time account and CI setup:

1. Create an R2 bucket named `ludus-beta-docs` in the account used by
   `R2_ACCOUNT_ID`. Keep it dedicated to this site: publication uses
   `rclone sync`, which removes obsolete objects.
2. Grant the existing `R2_ACCESS_KEY_ID` / `R2_SECRET_ACCESS_KEY` credentials
   object read/write access to this bucket in addition to the release buckets.
3. Add a masked GitLab variable `CLOUDFLARE_API_TOKEN`. Use Cloudflare's
   [Edit Cloudflare Workers token template](https://developers.cloudflare.com/fundamentals/api/reference/template/),
   scoped to the deployment account and the `ludus.cloud` zone. It must permit
   creating/deploying `ludus-beta-docs` and managing its Custom Domain
   (Workers Scripts and zone Workers Routes permissions). See
   [Cloudflare's permission reference](https://developers.cloudflare.com/workers/authorization/workers/).
   The job derives `CLOUDFLARE_ACCOUNT_ID` from `R2_ACCOUNT_ID`; no second account
   variable is needed.
4. Ensure `ludus.cloud` is an active Cloudflare zone in that account.
   `beta.ludus.cloud` must not already belong to another Worker, an R2 custom
   domain, or a conflicting DNS record. Wrangler provisions the Worker domain
   and its TLS certificate; do not point it directly at the bucket.
5. The existing build runner needs Node.js 22 or newer, npm, Yarn, and rclone.
   If credentials are protected variables, protect the `*-beta*` tag pattern
   so beta pipelines can access them. Cloudflare Workers/R2 account limits
   still apply independently of GitLab's plan.

The beta build uses `DOCS_CHANNEL=beta`, `DOCS_VERSION=$CI_COMMIT_TAG`,
`DOCS_URL=https://beta.ludus.cloud`, and `DOCS_BASE_URL=/`. It displays a
prerelease banner/version, disables production Algolia search and the sitemap,
and emits no-index metadata and `robots.txt`. The Worker also sends
`X-Robots-Tag: noindex, nofollow`. The API reference and its schema are local at
`/api/index.html` and `/api/ludus.openapi.yaml`. Production Pages and embedded
documentation retain their own origin/base-path settings.

Local documentation checks:

```bash
npm ci --prefix docs/r2-worker
npm test --prefix docs/r2-worker
npm run deploy --prefix docs/r2-worker -- --dry-run
DOCS_CHANNEL=beta DOCS_VERSION=2.4.0-beta.1 npm run build --prefix docs
```

The Worker tests use a real local Miniflare R2 binding. A successful build or
Wrangler dry run does not provision the remote bucket, DNS, TLS, or credentials;
those require the account setup above and a successful beta-tag pipeline.
