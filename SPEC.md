# rulebook specification (draft, version 1)

## Purpose

A user writes their editor configuration once and it works, unchanged, in every project. Today it does
not: to work correctly in a project, an editor needs facts that only hold for that project (which
formatters and linters, which versions, which settings), so someone writes glue for every pair of an
editor and a project: the user, in their configuration for each project, or the project, in files for
each editor (`.vscode/`, `devcontainer.json` customizations). With M editors and N projects that is M×N.

rulebook makes it M+N. Each party writes only its own facts, once, and one program composes them:

| Who | Writes, once | Where |
|---|---|---|
| The project | the language servers that decide what is correct for it: name, version, settings | `rulebook.toml` |
| The user | the language servers they want for comfort (completion, navigation, hints) | rulebook's user configuration |
| rulebook | how each server is started and installed | its table of servers |
| Each editor | how to start one language server, `rulebook lsp` | the editor's LSP client |

## Principle

Nothing is inferred. Every behavior follows mechanically from what is declared; where the protocol
leaves something unknowable (whether a server that does not answer a pull diagnoses by pushing, when
pushed diagnostics are complete), rulebook does not guess but uses only what it can know.

An editor reports what CI reports because both ask the same server, with the same settings, the same
question about the same text, through the same implementation.

## The project's declaration: `rulebook.toml`

The directory containing it is the project root.

```toml
version = 1
fail_on = "warning"

[[server]]
name    = "ruff"
version = "0.14.0"

[[server]]
name     = "basedpyright"
version  = "1.31.0"
settings = { basedpyright = { analysis = { typeCheckingMode = "strict" } } }
```

| Key | Required | Meaning |
|---|---|---|
| `version` | no | Version of this specification. Only `1` exists. |
| `fail_on` | no | The least severe diagnostic that fails `rulebook check`: `error` (default), `warning`, `information` or `hint`. How strict to be is the team's decision. |
| `server` | yes | The servers, in the order their formatting and fixes are applied. |
| `server.name` | yes | A server in rulebook's table. |
| `server.version` | yes | The version to install. Versions change results, so they are the project's. |
| `server.settings` | no | Settings for the server (see below). |

Unknown keys are errors.

A tool's own configuration stays in the tool's own file (`pyproject.toml`, `biome.json`, `.clangd`).
`settings` is for what a server takes only through LSP (gopls's `staticcheck`, for example).

## What the project's servers are used for

Only for what decides correctness:

- **Diagnostics**, by pull (`textDocument/diagnostic`). A server that does not answer pulls (method not
  found) contributes no diagnostics, in editors and in CI alike: LSP has no way to tell a server that
  diagnoses only by pushing from one that does not diagnose, nor when pushed diagnostics are complete.
  `rulebook check` names such servers.
- **Formatting** (`textDocument/formatting`), applied server by server in declaration order, each to
  the previous result, with fixed options (`tabSize = 4`, `insertSpaces = true`; formatting is
  configured in the tools' files, not by the editor).
- **Fixes**: the `source.fixAll` code actions, applied the same way.

Whether a server provides each of these is decided by asking it and taking its answer, not by the
capabilities it announces, which servers may register later at a time no one can know.

A project server's settings are the project's: values the declaration does not set are the server's own
defaults, the same everywhere, and the user cannot override them.

Completion, hover, navigation, hints and everything else are not taken from the project's servers.

## The user's declaration

`$RULEBOOK_USER_CONFIG`, or `rulebook/config.toml` in the user's configuration directory
(`~/.config/rulebook/config.toml` on Linux). It lists servers like the project's, without `fail_on`:

```toml
[[server]]
name    = "basedpyright"
version = "1.31.0"
```

The user's servers give everything that is not correctness. For files the project's servers do not
cover, their diagnostics, formatting and fixes are used too: tools the project does not declare are the
user's own business. A user's instance of a server the project also declares contributes only comfort;
its diagnostics, formatting and fixes are not used.

## The table of servers

How each server is started and installed is a fact about the server, not about any project, so it is
written once, in rulebook's table:

```toml
[ruff]
command  = ["ruff", "server"]
files    = ["*.py", "*.pyi"]
install  = { pypi = "ruff" }
init_key = "settings"
```

`files` are glob patterns: a pattern without `/` matches the file name at any depth, one with `/`
matches the path from the root; `**` matches any number of directories; `{a,b}` either alternative.
`install` is one of `pypi`, `npm` or `go`; a server without `install` must be in `PATH`. Settings are
sent as `initializationOptions` (under `init_key` when set) and answer `workspace/configuration` (as the
value of `section` when set, otherwise as the root).

Entries can be added or replaced with a file named by `$RULEBOOK_TABLE`.

## Uses

- `rulebook lsp`: one language server for editors, composed of the project's and the user's servers.
- `rulebook check [paths...]`: diagnose and format-check the files with the project's servers; exit
  status 1 when a diagnostic at least as severe as `fail_on`, or an unformatted file, is found.
- `rulebook fix [paths...]`: apply the project's servers' fixes and formatting to the files.
- `rulebook install`: install the declared servers. Servers are also installed when first needed, into
  `$RULEBOOK_CACHE` (default: `rulebook` in the user's cache directory), one directory per version.
