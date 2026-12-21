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

## Breaking Changes

dcum can ask a language model whether an update breaks your setup: Claude by default, or a model of any OpenAI-compatible API, including local ones like Ollama. The model reads the release notes between your version and the one you selected, together with the service's definition in your compose file, and reports only the changes that affect that service: a removed option you set, a renamed environment variable you use, a data migration for the volume you mount. It's off by default. Turn it on in `dcum.yaml`:

```yaml
breaking_changes:
  mode: manual # or auto
```

- `manual`: select an update, then press `b` in the terminal UI, or click **Check for breaking changes** under it in the web UI.
- `auto`: dcum checks each update it selects, and each one you select, as soon as you stop on it for a moment.

The result shows next to the update: ✓ no impact, ⚠ review, or ✗ breaking. Press `b` again, or open it in the web UI, to read what changes, how it affects the service, what to do about it, and the sources the model used. Language models make mistakes, so read the sources before a risky update.

### Claude

Without a `provider`, dcum uses the Claude API, with `claude-opus-5-5` unless `model` names another. Claude searches the web for release notes that dcum didn't find. It needs a Claude Console account (separate from a claude.ai subscription). The simplest way is to sign in once with the [`ant` CLI](https://platform.claude.com/docs/en/cli-sdks-libraries/cli/quickstart), which dcum then uses automatically:

```bash
ant auth login
```

Or create an [API key](https://platform.claude.com/keys/api-keys) and set it before you start dcum:

```bash
export ANTHROPIC_API_KEY='your key'
```

### OpenAI and compatible APIs

Set `provider: openai` to use any API compatible with OpenAI's Chat Completions, and `model` to the model to use:

```yaml
breaking_changes:
  mode: manual
  provider: openai
  model: gpt-5
```

That calls OpenAI with the key in `OPENAI_API_KEY`. For another provider, or a model server on your machine, set `base_url` too:

| Provider | `base_url` |
|---|---|
| OpenAI | `https://api.openai.com/v1` (the default) |
| Ollama | `http://localhost:11434/v1` |
| LM Studio | `http://localhost:1234/v1` |
| OpenRouter | `https://openrouter.ai/api/v1` |
| Google Gemini | `https://generativelanguage.googleapis.com/v1beta/openai` |
| Mistral | `https://api.mistral.ai/v1` |

```yaml
breaking_changes:
  mode: manual
  provider: openai
  model: qwen3
  base_url: http://localhost:11434/v1
```

Give the key of a provider other than OpenAI in `DCUM_BREAKING_CHANGES_API_KEY` (or `api_key` in the configuration file); `OPENAI_API_KEY` is only sent to OpenAI. Local servers need no key.

The model has to support tool calling. These models can't search the web, so dcum reads pages for them: the service's [changelog link](#changelog-links), the links in the release notes, and the links on pages they read, but no other URL, and nothing on a private network. For an image whose release notes aren't on GitHub, set `wud.link.changelog` to the page that has them. Small local models miss more than large ones.

### Where the release notes come from

dcum looks for the image's GitHub repository, in this order:

1. The service's `wud.link.changelog` label, or else its `wud.link.template` label, if it links to GitHub. It's the same link that `c` opens in the terminal UI; see [Changelog links](#changelog-links).
2. The `org.opencontainers.image.source` label of the image, which many images have.

From a GitHub repository, dcum reads the releases between the two versions and sends them to the model. Otherwise, or when the repository has none, the model looks for the release notes itself. It also gets the changelog link, filled in for the new version, so a link to a page elsewhere, like the project's website, adds to the GitHub releases. GitHub allows 60 requests an hour without signing in: set `GITHUB_TOKEN` to a [token](https://github.com/settings/tokens) (with no scopes, for public repositories) to allow more.

### What is sent to the model

The image name, both versions, the release notes, and the service's definition from your compose file. Values that look like secrets are replaced with `<redacted>` first: environment variables and labels whose names contain words like `password`, `secret`, `token` or `key`, command-line flags like `--api-key=…`, and passwords in URLs. Variable references like `${DB_PASSWORD}` are sent as they are, and dcum never reads your `.env` files for a check. With a model on your own machine, none of this leaves it, apart from fetching release notes and pages.

### Cost and cache

A hosted model bills the checks to your account. Each report says how many tokens it used, and a check uses more when an update spans many releases or the model has to look for the release notes. Reports are saved in `~/.cache/dcum/breaking_cache.json` for 30 days, so checking the same update again is free. A change to the service's definition, its labels, the provider or the model checks it again. Delete the file to check everything again.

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

### Breaking-Change Checks

`breaking_changes.mode` turns on checking updates with a language model: `disabled` (default), `manual` or `auto`. `provider` is `anthropic` (default) or `openai`, for any OpenAI-compatible API, with `model`, `base_url` and `api_key` to choose the model and where it is. See [Breaking Changes](#breaking-changes).

```yaml
breaking_changes:
  mode: manual
  provider: openai
  model: qwen3
  base_url: http://localhost:11434/v1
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
| `wud.link.changelog` | Address of the changelog that `c` opens in the terminal UI, and that [breaking-change checks](#breaking-changes) read. See [Changelog links](#changelog-links). |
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

`c` in the terminal UI opens the address in the service's `wud.link.changelog` label, or else its `wud.link.template` label. [Breaking-change checks](#breaking-changes) read it too. dcum fills in these variables from the version selected for the service, or its current version if none is:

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

dcum only uses `http` and `https` addresses.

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
