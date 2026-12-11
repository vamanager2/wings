# VAManager 2.0 Node installers

## Linux

```sh
curl -sSL https://<your-panel>/install-node.sh | sudo bash
```

The Panel serves the script with its edition and address filled in. The script:

- installs Docker Engine if it is missing;
- downloads the node binary for the right edition and CPU (amd64 or arm64) and checks it against `SHA256SUMS`;
- fetches the relay agents (playit, Pangolin) from their official releases, checking each against a pinned sha256;
- installs and starts the `vamanager2-node` systemd service and prints the pairing code.

Running the script again upgrades the node and keeps its pairing, configuration and servers.

| Option | Effect |
| --- | --- |
| `--panel URL` | Self-hosted: the Panel to pair with. |
| `--uninstall` | Unpair and remove the node. Game server data in `/var/lib/vamanager2` is kept. |
| `--uninstall --purge` | Also delete the configuration and all game server data. |
| `--yes` | Do not ask for confirmation. |

Files: `/usr/local/bin/vamanager2-node`, `/etc/vamanager2/` (keys, config), `/var/lib/vamanager2/` (servers), `/usr/local/lib/vamanager2/bin/` (relay agents).

## Windows 10 1809+ / 11

Download the installer from the Panel (Nodes > Add node > *download the installer*). There are two editions:

- `VAManager2-Node-Setup-<version>.exe` (cloud)
- `VAManager2-Node-Setup-SelfHosted-<version>.exe`

Setup checks the Windows build and that there is 10 GB free. It then downloads the relay agents, starts the node and shows the pairing code. It needs no WSL, Docker, virtualization or restart, so Windows Home works.

Unattended install:

```
VAManager2-Node-Setup-SelfHosted-<version>.exe /VERYSILENT [/PANEL=https://panel.example.com]
```

The pairing code is then written to `%ProgramData%\VAManager2\pairing.txt`. Setup logs to `%ProgramData%\VAManager2\logs\setup.log` and `%TEMP%\Setup Log *.txt`.

### What runs

- **The native node** (`vamanager2-node.exe`). It is the same node as on Linux, built for Windows, and game servers run as plain Windows processes (`environment/native`):
  - one hidden local account per server, `vam2-<12 hex>`;
  - a job object for memory and CPU limits;
  - ACLs that give each account only its own files.

  Eggs with a `native_installer` are installed by Go code (`installers/`) instead of a Docker script. Java runtimes come from Adoptium (`runtimes/`).
- **The `VAManager2Node` service** (`vamanager2-node-svc.exe`, LocalSystem). It starts automatically (delayed start) and is restarted on failure.
  - It starts the node with `VAM2_STOP_ON_STDIN_EOF=1`, and stops it by closing its standard input. A node that does not stop within 100 s is ended.
  - The node runs in a job object, so nothing outlives the service.
  - It starts the node again when it exits, with a growing delay.
  - It accepts pre-shutdown (3 minutes), so servers save their worlds when Windows shuts down.
- **Status page** at http://127.0.0.1:8098/. It shows the pairing code (large pixel type, Copy button), the relay and the logs. While a self-hosted node has no Panel address yet, it also proxies the node's setup page (127.0.0.1:8099).
- **Tray icon** (`vamanager2-tray.exe`). It starts at sign-in and shows Online/Offline, the relay, and the pairing code (click to copy). It has Open Panel and View logs.
- **Relay agents** in `<install dir>\agents`. They are downloaded by Setup (`vamanager2-node-svc fetch-agents`) or by the service from their official releases, checked against the sha256 digests pinned in `winnode/agents.go`. They are not shipped: the Pangolin CLI may not be redistributed.
- **Direct connections** (no relay). The node opens its servers' TCP and UDP ports in Windows Firewall, tracked in `network.json`.
- **Logs:**
  - the Windows Event Log (source `VAManager2Node`);
  - `%ProgramData%\VAManager2\logs\service.log` and `vamanager2-node.log`;
  - `node-console.log`, which holds what the node printed since its last start.

### Upgrading from the WSL-based node

When `%ProgramData%\VAManager2\distro\ext4.vhdx` exists and the native node is not set up yet, `install` moves the node over (`winnode/migrate.go`):

1. It runs the service once as the old `vamanager2svc` account in `migrate-wsl` mode. WSL distros belong to one user, and the new service is LocalSystem.
2. That run disables the node in the distro and stops its containers.
3. It tars `/etc/vamanager2` and `/var/lib/vamanager2` to `migrate\wsl-export.tar`.
4. `install` unpacks the archive:
   - Volumes, backups and archives go to the same folders. The rest of `/var/lib/vamanager2` goes to `data\`, and the configuration to the base folder.
   - Links become copies, and `win_args.txt` is put next to a linked `unix_args.txt`.
   - Names Windows cannot store are skipped with a warning.
5. It writes `migrate\done.json`, deletes the `vamanager2svc` account and keeps the distro file as a backup.

Linux paths in `config.yml` are replaced with the Windows defaults when it is loaded. If the export fails, `install` fails and the service is not switched over, so nothing pairs again by mistake.

### Uninstall

Uninstalling asks *Keep the game server data?* In every case it:

- stops the node and its servers;
- unpairs the node;
- removes the firewall rules;
- removes the service.

If you answer *No*, it also deletes the servers' accounts, the old WSL service account and distro if there are any, and `%ProgramData%\VAManager2`. A silent uninstall keeps the data.

Upgrades use the same AppId per edition. Keys, configuration and servers stay.

## Building

```sh
installer/build-release.sh v2.0.0          # dist/: Linux node (both editions, amd64/arm64), SHA256SUMS
installer/windows/build-stage.sh v2.0.0 dist  # dist/windows-{cloud,selfhosted}/: node, service, tray
iscc /DEdition=cloud /DAppVersion=2.0.0 /DStage=dist\windows-cloud installer\windows\VAManager2Node.iss
```

The release workflow (`.github/workflows/release.yaml`) does all of this when a `v*` tag is pushed. It publishes the assets to a draft release.

To sign the programs and installers, set two repository secrets:

- `WINDOWS_SIGN_PFX`: a base64-encoded `.pfx`;
- `WINDOWS_SIGN_PASSWORD`.

The relay agents are never bundled. Their licenses do not allow redistribution, so they are downloaded from the official releases. The Linux script downloads them; on Windows, a boot unit in the distro does.

The artwork comes from `installer/windows/art/generate.py`, which uses the brand pixel grids in the panel repo.

## Tests

| What | Command |
| --- | --- |
| Linux installer in Debian 12 and Ubuntu 24.04 containers: install, upgrade, checksum refusal, uninstall, purge | `panel/tests/installer/linux-installer-test.sh` |
| Windows service logic: supervising the node, restarts, stop and kill, WSL migration, relay agent downloads, firewall rules, uninstall, status page, tray | `go test ./winnode` (also on the Windows CI runner) |
| Native servers, installers and Java runtimes | `go test ./environment/native ./installers ./runtimes` |
| Installers against the real download sources | `VAM2_LIVE_INSTALLERS=1 go test ./installers -run Live` |

Service registration, the WSL migration's service run and the installer itself are compiled in CI but not run there. Check them on a real Windows 10 and Windows 11 machine before a release, including an upgrade over a WSL-based node.
