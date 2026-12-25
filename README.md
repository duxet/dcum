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

Saving changes only the services you selected: their `image:` in the compose file, or the variable in the `.env` file that their version comes from. If dcum can't change one of them, for example because its version comes from a variable that isn't set in a `.env` file, it saves nothing and tells you why.

Press `c` to open the changelog of the selected service in your browser, for the version you selected, or its current version if you selected none. dcum gets its address from the service's `wud.link.changelog` label; see [Changelog links](#changelog-links). Without a display to open a browser on, for example over SSH, dcum shows the address instead.

Images pinned to a digest, like `redis:7.2.4@sha256:…`, stay pinned: dcum checks the tag for updates, and saving looks up the digest of the new version in the registry and writes both.

To check private images, dcum uses the credentials you saved with `docker login`, like `docker pull` does.

Images whose tag isn't a version number, like `latest` or `edge`, show as "not a version": dcum can't tell which of their tags are newer. Use a version tag, or turn the tag into a version with the `wud.tag.transform` label (see [Labels](#labels)). Images pinned only to a digest, like `redis@sha256:…`, show the same way: put the version tag before the digest, like `redis:7.2.4@sha256:…`, to check them.

## Command line

dcum can also check and update without a UI, for example in scripts:

```bash
dcum check
dcum update db=16.4 cache=7.4.0-alpine
```

`dcum check` lists the services in the current directory and its subdirectories with their available updates. It uses cached results that are younger than `cache_ttl`; add `--refresh` to check the registries anyway.

`dcum update` changes only the services you name, to any version their registry has. If it can't update one of them, it changes nothing and tells you why. When several compose files have a service with the same name, put the file before it: `dcum update media/compose.yml:db=16.4`. Services whose version comes from the same variable in a `.env` file change together.

With `--json`, both print their result as JSON. `dcum check --json` gives each service:

| Field | Description |
|---|---|
| `file`, `service`, `image`, `current` | Where the service is, its image and its version. |
| `status` | `update-available`, `up-to-date`, `not-version` (for a tag like `latest`) or `failed`. `error` has the reason for the last two. |
| `updates` | The newest `patch`, `minor` and `major` update, each left out if there is none. |
| `suggested` | The update the UIs would select, given `autoselect_max` and the service's labels. |
| `changelog` | The [changelog link](#changelog-links) of the suggested version, or else of the current one. |

`container`, `digest`, `envVar` and `envFile` are there for services that have them. Compose files that couldn't be read are listed in `skipped`. For example, to list the available patch updates:

```bash
dcum check --json | jq -r '.services[] | select(.updates.patch) | "\(.service)=\(.updates.patch)"'
```

Errors and warnings go to stderr. The exit status is 0 on success, 1 if something failed and 2 for a mistake in the command. `dcum check` also exits with 1 if it couldn't check a service or read a compose file, after printing the rest.

### Coding agents

To let a coding agent such as Claude Code manage your images, tell it about these commands in the `CLAUDE.md` next to your compose files:

```markdown
Use dcum to update container images. `dcum check --json` lists the available
updates, and `dcum update SERVICE=VERSION...` applies the ones I approve. Read
the changelog before suggesting a major update.
```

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

### Automatic Version Selection

Set `autoselect_max` to the highest update level (`patch`, `minor` or `major`) that dcum selects automatically for all services. The default is `major`.

```yaml
autoselect_max: minor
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

Without `wud.tag.include`, dcum only suggests tags like the current one, so an update keeps the image variant: `redis:7.0.0-alpine` only gets other `-alpine` tags, and `traefik:v2.10.4` only `v` tags. A pre-release such as `-rc1` can also update to the release. An update also keeps how many version numbers the tag has: `postgres:16` gets `17`, not `17.2`, and `nginx:1.21` gets `1.27`, not `1.21.6`. If the registry has no such tag for the newest release, dcum suggests the more precise one, so that the update isn't missed. Use `wud.tag.include` to choose tags yourself.

### Limiting automatic selection

After checking for updates, dcum selects the lowest available update for each service (patch, then minor, then major). Some services, like databases, need extra care for major upgrades. Set `dcum.autoselect.max` to stop dcum from selecting those automatically (or set `autoselect_max` in the configuration file to do it for all services):

```yaml
services:
  db:
    image: postgres:16.4
    labels:
      - 'dcum.autoselect.max=minor'
```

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
