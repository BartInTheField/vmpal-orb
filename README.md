# vmpal-orb

Run [Amp self-hosted orbs](https://ampcode.com/docs/orbs/self-hosted) as [VMPal](https://vmpal.com) VMs on your Mac.

Each Amp thread gets its own Linux VM, cloned on the fly from a template VM. Clones are instant
(APFS copy-on-write), so a new orb is ready to run commands in about **8 seconds**.

```
Amp ──jobs over HTTPS──▶ amp orb provider ──runs──▶ vmpal-orb ──▶ vmpal clone / start / stop / delete
                                                         │
                                                         └──▶ vmpal exec: systemctl restart amp-orb-bootstrap
                                                                             (amp orb bootstrap, inside the VM)
```

## Setup (about 15 minutes, most of it the first VM install)

You need VMPal, Go 1.25+, and the [Amp CLI](https://ampcode.com/manual).

1. Install the binary:
   ```sh
   make install            # → ~/.local/bin/vmpal-orb
   ```
2. Make the template VM (Ubuntu Server, terminal-only, 4 CPUs / 8 GB / 32 GB disk):
   ```sh
   vmpal-orb template create
   ```
3. In Amp, open **Settings → Orbs → Add Orb Provider**, name it (e.g. `mac-vmpal`), and copy the `aop_live_…` token. It is shown once.
4. Save the token in the Keychain (paste, then Enter):
   ```sh
   vmpal-orb token set
   ```
5. Start the provider as a LaunchAgent (runs at login, restarts if it dies):
   ```sh
   vmpal-orb service install
   ```
6. Check everything:
   ```sh
   vmpal-orb doctor
   ```

Then start a thread on it: in the composer pick **Orb → Self-Hosted → mac-vmpal**, or

```sh
amp -ox "your first message" --orb-provider mac-vmpal
```

## How the lifecycle maps to VMPal

| Amp job | What vmpal-orb does |
|---|---|
| `spawn`, new orb | `vmpal clone <template> --name $ORB_ID` (or the snapshot VM), optional `vmpal set` for size, `vmpal start --wait --background`, then starts `amp orb bootstrap` in the VM |
| `spawn`, existing orb | `vmpal start` (a suspended orb picks up where it left off in about 2 seconds), then bootstrap with the new token |
| `pause` | removes the token, `vmpal suspend`, which keeps memory, so the agent, terminals and portal services keep running (falls back to shutting down) |
| `pause` with `ORB_SNAPSHOT_ID` | removes the token, `vmpal stop` (falls back to `--force`), and clones the stopped orb as `amp-snapshot-<id>` |
| `delete` | `vmpal delete --force --permanently` |

Every operation is idempotent, holds a per-orb lock, and finishes well inside Amp's five-minute limit.
Project snapshots are supported: a thread that names a snapshot clones `amp-snapshot-<id>` and skips `.agents/setup`.

## The template

`vmpal-orb template create` installs `baseOS:Ubuntu Server 26.04.1 LTS` (change with `--system`, see `vmpal systems`) and provisions it per Amp's
[image requirements](https://ampcode.com/docs/orbs/self-hosted#bring-your-own-image):

- `user` account with passwordless sudo, home `/home/user`
- git, curl, tmux, ripgrep, jq, build-essential, openssh-client, Node.js + npm, gh
- Amp CLI at `/usr/local/bin/amp` (in `/opt/amp`, owned by `user` so it can self-update)
- `amp-orb-bootstrap.service`: runs `amp orb bootstrap` as `user` with the token from `/etc/amp-orb/env` (root-only)
- automatic upgrades off, so they don't fight `.agents/setup` for the apt lock
- empty `/etc/machine-id`, so each clone gets its own ID and DHCP lease
- **no shared folders, clipboard or drag and drop**: VMPal shares `~/Downloads` with new VMs by default; the template drops it, so agents can't reach your Mac's files

Add your own toolchains by starting the template (`vmpal start amp-orb-template`), installing them, and shutting it down. Or edit
`internal/template/provision.sh` and run `vmpal-orb template update`, which also updates packages and Amp. New orbs pick up template changes; existing ones keep their disk.

Amp brings `amp` in each new orb up to its latest release before the agent starts, a 150 MB download when the template's copy is old. Run `vmpal-orb template update` now and then to keep that check a no-op.

The orb token never appears on a command line: it goes from the provider's environment through `vmpal exec --env ORB_TOKEN` into a root-only file.

## Settings

Environment variables. `service install` saves the ones set when you run it into the LaunchAgent.

| Variable | Default | |
|---|---|---|
| `VMPAL_ORB_TEMPLATE` | `amp-orb-template` | VM orbs are cloned from |
| `VMPAL_ORB_CPUS` | template's | CPUs per orb |
| `VMPAL_ORB_MEMORY` | template's | GB of memory per orb |
| `VMPAL_ORB_TYPES` | `default=4:8,large=8:16` | CPUs and GB of memory per orb type; `VMPAL_ORB_CPUS` and `VMPAL_ORB_MEMORY` apply only when it has no `default` |
| `VMPAL_ORB_SNAPSHOT_PREFIX` | `amp-snapshot-` | name prefix of snapshot VMs |
| `VMPAL_ORB_VMPAL` | `vmpal` on PATH, else the binary inside VMPal.app | |
| `VMPAL_ORB_STATE_DIR` | `~/Library/Application Support/vmpal-orb` | per-orb locks |
| `AMP_ORB_PROVIDER_TOKEN` | Keychain | overrides the stored token |

### Orb types

In Amp, open **Settings → Orbs**, edit the provider, and add the orb types `default` and `large` under **Orb types**. Members then pick a type when they start a thread, and Amp passes it as `ORB_TYPE`. vmpal-orb sizes a new orb by its type: `default` (or none) gets 4 CPUs and 8 GB, `large` 8 CPUs and 16 GB. A thread keeps its type for life; a type Amp sends that `VMPAL_ORB_TYPES` lacks fails the spawn with a hint.

Example: add a `huge` type.

```sh
VMPAL_ORB_TYPES=default=4:8,large=8:16,huge=12:32 vmpal-orb service install
```

## Day to day

```sh
vmpal-orb list               # orb, snapshot and template VMs
vmpal-orb service status     # launchd state, pid, last exit code
vmpal-orb service logs       # follow the provider log (~/Library/Logs/vmpal-orb/provider.log)
vmpal-orb serve              # run the provider in the foreground instead of as a service
vmpal-orb service uninstall
```

Debug one orb: `vmpal ssh amp-T-…`, then `journalctl -u amp-orb-bootstrap -f`.

Run one job by hand (what the provider does):

```sh
ORB_OPERATION=delete ORB_ID=amp-T-… vmpal-orb
```

## Limits

- A suspended orb keeps its memory in a file next to its disk, up to the orb's memory size. An orb paused to save a snapshot is shut down and loses its memory; its next start is a cold boot, about 7 seconds.
- `ORB_IMAGE` is ignored: orbs are VMs, not containers. Customize the template instead.
- Saving a snapshot deletes the project's older snapshot VMs (`amp-snapshot-*`) of the same orb type, so each project keeps one per type. `amp projects snapshots delete` doesn't reach them; delete them with `vmpal delete <name> --permanently`.
- Run one provider per token (Amp splits jobs between providers on one token).
- The Mac must be awake and logged in: vmpal runs as the logged-in user.

## Development

```sh
make test
make build    # → bin/vmpal-orb
```
