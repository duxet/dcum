# Configuration Examples

## Using a Configuration File

Create a `dcum.yaml` file in your project root or home directory:

```yaml
exclude_patterns:
  - "**/node_modules/**"
  - "**/.git/**"
  - "**/vendor/**"
  - "**/dist/**"
  - "**/build/**"
  - "**/target/**"
  - "**/.venv/**"
  - "**/venv/**"

autoselect_max: minor
cache_ttl: 12h
```

## Automatic Version Selection

`autoselect_max` sets the highest update level that dcum selects automatically after checking for updates. It applies to all services:

- `patch` - select patch updates only
- `minor` - select patch or minor updates
- `major` - select any update (default)

Updates above this level are still listed and can be selected manually with Enter. The `dcum.autoselect.max` label on a service overrides this setting, so you can lower it for one service (e.g. a database) or raise it for one service when the global setting is lower. An invalid value stops dcum at startup with an error.

## Registry Cache

`cache_ttl` sets how long dcum reuses the updates it found in the registries before looking them up again. Use a duration like `30m`, `12h` or `1h30m` (default `1h`), or `0` to check the registries on every start. Refreshing always checks them, whatever `cache_ttl` is. A value without a unit, like `3600`, stops dcum at startup with an error.

## Breaking-Change Checks

`breaking_changes` turns on asking a language model whether an update breaks a service (see [Breaking Changes](README.md#breaking-changes)):

```yaml
breaking_changes:
  mode: manual
  provider: openai
  model: qwen3
  base_url: http://localhost:11434/v1
```

- `mode`: `disabled` (default) never checks; `manual` checks the selected update when you press `b` in the terminal UI or click **Check for breaking changes** in the web UI; `auto` checks every update that is selected, automatically or by you.
- `provider`: `anthropic` (default) for the Claude API, or `openai` for any API compatible with OpenAI's Chat Completions, like OpenAI's, Ollama, LM Studio or OpenRouter.
- `model`: the model that reads the release notes. With `anthropic` it defaults to `claude-opus-5-5`; with `openai` you have to set it.
- `base_url`: where the API is, if not at the provider's usual address, like `http://localhost:11434/v1` for Ollama.
- `api_key`: the API key, if it isn't in `ANTHROPIC_API_KEY` (or saved by `ant auth login`) for Claude, or in `OPENAI_API_KEY` for OpenAI. Prefer setting `DCUM_BREAKING_CHANGES_API_KEY` to keeping it in this file. `OPENAI_API_KEY` is only sent to OpenAI's own API.

Set `GITHUB_TOKEN` too if you check many updates, so GitHub allows more requests for release notes. A `mode` or `provider` dcum doesn't know, `provider: openai` without a `model`, or a `base_url` that isn't an http or https URL stops dcum at startup with an error.

## Using Environment Variables

You can also configure dcum using environment variables with the `DCUM_` prefix. Nested settings use underscores: `ui.show_container` is `DCUM_UI_SHOW_CONTAINER`.

```bash
# Set exclusion patterns via environment variable
export DCUM_EXCLUDE_PATTERNS="**/node_modules/**,**/.git/**,**/vendor/**"

# Never select major updates automatically
export DCUM_AUTOSELECT_MAX=minor

# Check the registries on every start
export DCUM_CACHE_TTL=0

# Show container names
export DCUM_UI_SHOW_CONTAINER=true

# Check each selected update for breaking changes with a local model
export DCUM_BREAKING_CHANGES_MODE=auto
export DCUM_BREAKING_CHANGES_PROVIDER=openai
export DCUM_BREAKING_CHANGES_MODEL=qwen3
export DCUM_BREAKING_CHANGES_BASE_URL=http://localhost:11434/v1

# Require a password for the web UI
export DCUM_WEB_PASSWORD='choose a password'

# Run dcum
./dcum
```

## Configuration Precedence

Configuration is loaded in the following order (later sources override earlier ones):

1. Default values (built into the application)
2. Configuration file (searched in order):
   - `./dcum.yaml`
   - `~/.config/dcum/dcum.yaml`
   - `~/dcum.yaml`
   - `/etc/dcum/dcum.yaml`
3. Environment variables (with `DCUM_` prefix)

## Pattern Syntax

Exclusion patterns use glob syntax:

- `*` - matches any sequence of characters (except `/`)
- `**` - matches any sequence of characters (including `/`)
- `?` - matches any single character
- `[abc]` - matches any character in the set
- `[a-z]` - matches any character in the range

Patterns are matched against paths relative to the directory dcum scans, so `build/**` excludes only the `build` directory at the top, while `**/build/**` excludes every `build` directory.

### Examples

```yaml
exclude_patterns:
  # Exclude all node_modules directories
  - "**/node_modules/**"
  
  # Exclude all .git directories
  - "**/.git/**"
  
  # Exclude specific directory by name
  - "**/my-excluded-dir/**"
  
  # Exclude all directories starting with "test"
  - "**/test*/**"
  
  # Exclude all files ending with .bak
  - "**/*.bak"
```

## Testing Your Configuration

To verify your configuration is working correctly, you can:

1. Create a `dcum.yaml` file with your exclusion patterns
2. Run dcum and observe which directories are scanned
3. Check the console output for any scanning messages

The application will skip directories matching your exclusion patterns and won't scan for docker-compose files within them.
