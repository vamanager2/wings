<p align="center">
  <img alt="VAManager 2.0" src=".github/assets/icon.svg" height="96" style="image-rendering: pixelated">
</p>

# VAManager 2.0 Node (`vamanager2-node`)

The node daemon for [VAManager 2.0](https://github.com/vamanager2/panel). It runs game servers in Docker containers
and is controlled by a VAManager 2.0 Panel.

Nodes are built to run at home behind NAT: they connect out to the Panel, are added with a pairing code, and never
need inbound ports. Configuration lives in `/etc/vamanager2`, data in `/var/lib/vamanager2`.

Installation and editions (cloud / selfhosted) are covered in the Panel docs:
[INSTALL.md](https://github.com/vamanager2/panel/blob/vamanager2/main/docs/INSTALL.md),
[EDITIONS.md](https://github.com/vamanager2/panel/blob/vamanager2/main/docs/EDITIONS.md).

## Relationship to Pterodactyl Wings

This is a fork of [Pterodactyl Wings](https://github.com/pterodactyl/wings) 1.x (MIT). It is not affiliated with or
endorsed by Pterodactyl. Pterodactyl® is a registered trademark of its owners. The Wings HTTP API and the egg format are
kept unchanged so upstream fixes and eggs still apply. See [NOTICE](NOTICE) and [LICENSE](LICENSE).

## Building

```
make build        # build/vamanager2-node_linux_{amd64,arm64}
go test ./...
```

## License

MIT. The original Pterodactyl copyright notice is kept in [LICENSE](LICENSE).
