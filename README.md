# rulebook

Write your editor configuration once, and have it work correctly in every project.

A project declares the language servers that decide what is correct for it (`rulebook.toml`). You
declare the servers you want for comfort, once, for all projects. Your editor starts one language
server, `rulebook lsp`, which runs both sets and combines them. CI runs the project's servers through
the same program, so your editor reports what CI reports.

```
  rulebook.toml (project)      your configuration (user)      rulebook's table of servers
            └──────────────────────────┬──────────────────────────────┘
                                    rulebook
                   ┌───────────────────┴───────────────────┐
        rulebook lsp: one language server        rulebook check / fix: CI
        ┌───────────┴───────────┐
     Neovim                  VS Code …
```

See [SPEC.md](SPEC.md) for the rules.

## A project

```toml
# rulebook.toml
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

The project's servers give diagnostics, formatting and fixes, with the project's settings, in editors and
in CI. Tools keep their own configuration files (`pyproject.toml` here). See
[examples/python](examples/python).

In CI, in the project's environment:

```sh
rulebook check --report github   # exit status 1 on problems; annotations on GitHub
```

`rulebook fix` applies the fixes and formatting to the files.

## You

```toml
# ~/.config/rulebook/config.toml
[[server]]
name    = "basedpyright"
version = "1.31.0"
```

Your servers give completion, hover, navigation and the rest, in every project, and diagnostics and
formatting for files the project does not cover.

Then start `rulebook lsp` from your editor, instead of configuring each server in it.

Neovim (0.11 or later) needs no plugin:

```lua
vim.lsp.config("rulebook", { cmd = { "rulebook", "lsp" }, root_markers = { "rulebook.toml", ".git" } })
vim.lsp.enable("rulebook")
```

Format with `vim.lsp.buf.format()`, fix with
`vim.lsp.buf.code_action({ context = { only = { "source.fixAll" } }, apply = true })`.

VS Code needs an extension to start a language server:
[rulebook-vscode](https://github.com/upnt/rulebook-vscode).

## Servers

The servers rulebook knows are in [internal/decl/servers.toml](internal/decl/servers.toml): ruff,
basedpyright, pyright, gopls, biome, oxlint, taplo, yaml-language-server, bash-language-server.
Servers are installed at the declared version into rulebook's cache when first needed (`rulebook
install` does it ahead of time); installing needs Python (`pypi`), npm (`npm`) or Go (`go`) in the
environment. Add servers with a file named by `RULEBOOK_TABLE`.

Servers installed from PyPI or npm are their publishers' builds; on NixOS they do not run outside a
container.

## Development

```sh
go test ./...
```

`RULEBOOK_LSP_TRACE=FILE` logs every message between rulebook, the editor and the servers.
