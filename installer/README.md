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

## Windows 10 22H2+ / 11

Download the installer from the Panel (Nodes > Add node > *download the installer*). There are two editions:

- `VAManager2-Node-Setup-<version>.exe` (cloud)
- `VAManager2-Node-Setup-SelfHosted-<version>.exe`

Setup checks the Windows build, that virtualization is on, and that there is 10 GB free. It installs WSL if needed. If WSL needs a restart, Setup continues automatically after you sign in again. Setup then starts the node and shows the pairing code.

Unattended install:

```
VAManager2-Node-Setup-SelfHosted-<version>.exe /VERYSILENT [/PANEL=https://panel.example.com]
```

The pairing code is then written to `%ProgramData%\VAManager2\pairing.txt`. The setup log is in `%TEMP%\Setup Log *.txt`.

### What runs

- **WSL distro.** The unmodified Linux node runs in a WSL 2 distro called `VAManager2`: Ubuntu 24.04 with systemd and Docker.
- **The `VAManager2Node` service** (`vamanager2-node-svc.exe`). It starts automatically (delayed start) and is restarted on failure. On start it:
  1. creates the distro (first start only, which takes a few minutes);
  2. copies the node binary from the install folder into the distro, which is how upgrades reach it;
  3. keeps the distro running and watches the node.

  On stop, it stops the node and then the distro.
- **Service account.** The service runs as a hidden local account, `vamanager2svc`, because WSL cannot run under LocalSystem ([microsoft/WSL#11280](https://github.com/microsoft/WSL/issues/11280)).
  - The account has a random password, and every install replaces it.
  - It may only log on as a service; interactive, remote and network logons are denied.
  - It is a local administrator, because it manages firewall and port-forwarding rules.
- **Status page** at http://127.0.0.1:8098/. It shows the pairing code (large pixel type, Copy button), the relay, the open ports and the logs. While a self-hosted node has no Panel address yet, it also proxies the node's setup page.
- **Tray icon** (`vamanager2-tray.exe`). It starts at sign-in and shows Online/Offline, the relay, and the pairing code (click to copy). It has Open Panel and View logs.
- **Direct connections** (no relay). The service opens the game ports in Windows Firewall.
  - On Windows 11 22H2+, WSL uses mirrored networking.
  - On Windows 10, TCP ports are forwarded with `netsh interface portproxy`. Windows cannot forward UDP that way, so UDP games (for example Bedrock) need a relay or Windows 11.
- **Logs:**
  - the Windows Event Log (source `VAManager2Node`);
  - `%ProgramData%\VAManager2\logs\service.log`;
  - the node's journal, available through the status page.

### Uninstall

Uninstalling asks *Keep the game server data?* In every case it:

- unpairs the node;
- removes the firewall and port rules;
- removes the service.

If you answer *No*, it also deletes the distro, the service account and `%ProgramData%\VAManager2`. A silent uninstall keeps the data.

Upgrades use the same AppId per edition. Keys, configuration and servers stay.

## Building

```sh
installer/build-release.sh v2.0.0          # dist/: Linux node (both editions, amd64/arm64), SHA256SUMS
installer/windows/build-stage.sh dist      # dist/windows-{cloud,selfhosted}/: service, tray, rootfs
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
| Windows service logic: WSL import, node sync, networking rules, uninstall, status page, tray | `go test ./winnode` |
| The rootfs booted under systemd, with the service's in-distro steps run against it | `installer/windows/test-rootfs.sh dist` |

The Windows-only code (service registration, the service account, the Event Log) and the installer itself are compiled in CI. They must be checked on a real Windows 10 and Windows 11 machine before a release.
