# dcum

A terminal UI for managing docker-compose container image versions.

## Installing

Each [release](https://github.com/duxet/dcum/releases) has binaries for Linux, macOS and Windows. You can also install dcum with Go:

```bash
go install github.com/duxet/dcum/cmd/dcum@latest
```

Run `dcum --version` to see which version you have.

## Usage

Run dcum to start the UI. App will automatically find all docker-compose files in the current directory and subdirectories. All found container images will be displayed in a table. For each record you will be able to pick the version you want to upgrade to. After you have selected the versions you want to upgrade to, you can apply the changes.

Saving changes only the services you selected: their `image:` in the compose file, or the variable in the `.env` file that their version comes from. Services that share a variable, or an image through a YAML anchor, always have the same version, so selecting a version for one selects it for all of them. If writing one of the files fails, dcum puts back the ones it already changed and tells you why.

dcum can't change some images, for example because their version comes from a variable that isn't set in a `.env` file, or because you can't write to their compose file. Their updates show as "can't save", and you can't select them, so that they don't get in the way of the others. Press Enter on one to see why; the web UI shows it below the versions.

Press `c` to open the changelog of the selected service in your browser, for the version you selected, or its current version if you selected none. dcum gets its address from the service's `wud.link.changelog` label; see [Changelog links](#changelog-links). Without a display to open a browser on, for example over SSH, dcum shows the address instead.

Images pinned to a digest, like `redis:7.2.4@sha256:…`, stay pinned: dcum checks the tag for updates, and saving looks up the digest of the new version in the registry and writes both.

To check private images, dcum uses the credentials you saved with `docker login`, like `docker pull` does.

Images whose tag isn't a version number, like `latest` or `edge`, show as "not a version": dcum can't tell which of their tags are newer. Use a version tag, or turn the tag into a version with the `wud.tag.transform` label (see [Labels](#labels)). Images pinned only to a digest, like `redis@sha256:…`, show the same way: put the version tag before the digest, like `redis:7.2.4@sha256:…`, to check them.

## Web UI

dcum can also run in your browser instead of the terminal:

```bash
dcum --web
```

It scans the current directory like the terminal UI and serves the same table at http://127.0.0.1:8080, grouped by compose file. Pick a version for each service, then click **Save** to write the changes to your compose and `.env` files. **Refresh** scans the compose files again and checks the registries, ignoring cached results, and **Updates only** hides services without updates. Opening the page refreshes results that are older than `cache_ttl`. Press Ctrl+C to stop the server.

Use `--listen` to serve it on another address:

```bash
dcum --web --listen 0.0.0.0:9000
```

The web UI only listens on localhost by default. Anyone who can reach it can change your compose files, so before you use `--listen` with another address, set a password with `DCUM_WEB_PASSWORD` (or `web.password` in the configuration file), which the browser then asks for:

```bash
export DCUM_WEB_PASSWORD='choose a password'
dcum --web --listen 0.0.0.0:9000
```

Over plain HTTP the password isn't encrypted, so outside a network you trust, put dcum behind a reverse proxy with HTTPS.

## Configuration

dcum can be configured using a YAML configuration file. The configuration file can be placed in one of the following locations (in order of precedence):

1. `./dcum.yaml` (current directory)
2. `~/.config/dcum/dcum.yaml`
3. `~/dcum.yaml`
4. `/etc/dcum/dcum.yaml`

You can also use environment variables with the `DCUM_` prefix.

### Exclusion Patterns

You can exclude directories and files from scanning using glob patterns:

```yaml
exclude_patterns:
  - "**/node_modules/**"
  - "**/.git/**"
  - "**/vendor/**"
  - "**/dist/**"
  - "**/build/**"
```

Default exclusion patterns (if no config file is found):
- `**/node_modules/**`
- `**/.git/**`
- `**/vendor/**`

dcum skips folders it isn't allowed to read, such as the data folder of a database, and lists them when it starts. Exclude them to stop that.

### Automatic Version Selection

Set `autoselect_max` to the highest update level (`patch`, `minor` or `major`) that dcum selects automatically for all services. The default is `minor`, because major updates can need changes to your setup or data.

```yaml
autoselect_max: patch
```

The `dcum.autoselect.max` label overrides it per service (see [Labels](#labels)).

### Registry Cache

dcum reuses the updates it found in the registries for `cache_ttl` (default `1h`), so starting it again soon after doesn't look them all up again. Refreshing (`r` in the terminal UI, Refresh in the web UI) scans the compose files again and always checks the registries. Set `cache_ttl` to a duration like `30m` or `12h`, or to `0` to check on every start.

```yaml
cache_ttl: 12h
```

### Container Names

Set `ui.show_container` to `true` to show each service's `container_name` in an extra column:

```yaml
ui:
  show_container: true
```

See `dcum.yaml.example` for a complete configuration example.

## Labels

Update checks can be tuned per service with labels in your compose files:

| Label | Description |
|---|---|
| `wud.tag.include` | Only tags matching this regex are considered. |
| `wud.tag.exclude` | Tags matching this regex are ignored. |
| `wud.tag.transform` | `pattern => replacement` applied to tags before comparing versions. |
| `dcum.autoselect.max` | Highest update level selected automatically: `patch`, `minor` or `major`. Overrides `autoselect_max` from the configuration file. |
| `wud.link.changelog` | Address of the changelog that `c` opens in the terminal UI. See [Changelog links](#changelog-links). |
| `wud.link.template` | Used like `wud.link.changelog` by services without that label. |

The `wud.*` labels follow the [What's Up Docker](https://getwud.github.io/wud/) format.

Without `wud.tag.include`, dcum only suggests tags like the current one, so an update keeps the image variant: `redis:7.0.0-alpine` only gets other `-alpine` tags, and `traefik:v2.10.4` only `v` tags. A pre-release such as `-rc1` can also update to the release. An update also keeps how many version numbers the tag has: `postgres:16` gets `17`, not `17.2`, and `nginx:1.21` gets `1.27`, not `1.21.6`. If the registry has no such tag for the newest release, dcum suggests the more precise one, so that the update isn't missed. Tags that are numbered in another way, such as the date `20250108` next to `3.21`, aren't suggested. Use `wud.tag.include` to choose tags yourself.

### Limiting automatic selection

After checking for updates, dcum selects the lowest available patch or minor update for each service. Set `dcum.autoselect.max` to `patch` for services that need extra care, or to `major` for services whose major updates dcum should select, too, when there's no lower one (or set `autoselect_max` in the configuration file to do it for all services):

```yaml
services:
  db:
    image: postgres:16.4
    labels:
      - 'dcum.autoselect.max=patch'
```

dcum never selects these updates by itself:

- From a version like `10.11.11` to a calendar version like `2021.12.16`: the higher number doesn't tell that it's newer.
- Different versions for services that share theirs. They're only updated when the same version is the default for all of them.

Higher updates are still listed: when none is selected, the New v column shows `- ↑`, and you can press Enter to cycle to the major version yourself. A value other than `patch`, `minor` or `major` turns off automatic selection for that service.

### Changelog links

`c` in the terminal UI opens the address in the service's `wud.link.changelog` label, or else its `wud.link.template` label. dcum fills in these variables from the version selected for the service, or its current version if none is:

| Variable | Value for `v1.2.3-rc1` |
|---|---|
| `${major}`, `${minor}`, `${patch}` | `1`, `2` and `3` |
| `${prerelease}` | `rc1` |
| `${original}` | `v1.2.3-rc1` |
| `${transformed}` | The tag after `wud.tag.transform` |

In compose files, `${…}` is the value of an environment variable, so write `$${…}` instead:

```yaml
services:
  server:
    image: ghcr.io/immich-app/immich-server:v1.120.0
    labels:
      - 'wud.link.changelog=https://github.com/immich-app/immich/releases/tag/v$${major}.$${minor}.$${patch}'
```

dcum only opens `http` and `https` addresses.

## Building

To build the project, run:

```bash
go build -o dcum ./cmd/dcum
```

To run it directly:

```bash
go run ./cmd/dcum
```

### Releasing

Pushing a version tag, such as `v1.0.0`, builds the binaries and publishes them as a GitHub release; see `.goreleaser.yaml`. Pull requests build them too, without publishing, to check the release still works.
