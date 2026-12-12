# Contributing to DAIV Sandbox

Thank you for your interest in contributing to DAIV Sandbox! This document provides guidelines and instructions for contributing to the project. By participating in this project, you agree to abide by its terms.

## Table of Contents

- [Code of Conduct](#code-of-conduct)
- [Development Guidelines](#development-guidelines)
  - [Tooling](#tooling)
  - [Code Style](#code-style)
  - [Testing](#testing)
- [Making Contributions](#making-contributions)
  - [Branch Naming Convention](#branch-naming-convention)
  - [Commit Messages](#commit-messages)
  - [Pull Request Process](#pull-request-process)
- [Reporting Issues](#reporting-issues)
- [License](#license)

## Code of Conduct

We expect all contributors to be respectful and constructive. Please ensure that your interactions with the community are positive and inclusive.

## Development Guidelines

### Tooling

DAIV Sandbox is a Go service (Go 1.25) with a Python test and benchmark harness (Python 3.14). You need Docker,
`make` and [uv](https://docs.astral.sh/uv/). Go does not need to be installed: every Go target in the `Makefile` runs
in the `golang:1.25-trixie` image.

### Code Style

- **Go**: `gofmt` and `go vet`.
- **Python** (the harness in `tests/`, `bench/`, `testinfra/`, `deploy/` and `browser/`): [ruff](https://github.com/astral-sh/ruff), line length 120, target Python 3.14 (`browser/*.py` 3.13, the browser image's interpreter).

Commands:

- **Check everything CI checks**: `make lint` (gofmt, go vet, the agent's dependencies, the names check) and `uv run --only-group=dev ruff check .` plus `uv run --only-group=dev ruff format --check .`
- **Fix formatting**: `make lint-fix` (gofmt, `ruff check --fix`, `ruff format`)
- **Settings documentation**: `make check-docs` checks that the code, `deploy/env.example`, the README and the upgrade guide name the same settings

We use [prek](https://prek.j178.dev/quickstart/#already-using-pre-commit) as a drop-in replacement
for `pre-commit` to run the hooks defined in `.pre-commit-config.yaml`. The Go hooks call `make`, so they run Go in
Docker too:

```bash
uv run --only-group=dev prek run --all-files
uv run --only-group=dev prek install -f
```

Before submitting a pull request, ensure your code passes all linting checks:

```bash
make lint-fix
make lint
```

### Testing

1. **Go tests**: `make test` (`go test -race ./...`), and `make test-docker` for the Docker driver's tests against the
   host's Docker daemon.
2. **Harness unit tests**: `make unit`.
3. **End to end**: `make images up e2e` builds the `:dev` images, starts the two-node dev stack (`compose.yml`) and
   runs `tests/e2e`; `make e2e K=<expression>` runs a slice, and `make down` tears the stack down. `make images` needs
   the Django archive in `bench/.cache`, which the benchmarks download.
4. **DAIV's client**: `make contract DAIV_DIR=<a DAIV checkout>` runs DAIV's own client against the dev stack.

When writing tests:

- Go tests sit next to the code they test, as `*_test.go`.
- Harness tests go in `tests/unit` (no Docker) or `tests/e2e` (a running dev stack); file names start with `test_`.

## Making Contributions

### Branch Naming Convention

Use descriptive branch names that reflect the purpose of your changes:

- `feat/description` for new features
- `fix/description` for bug fixes
- `chore/description` for chores
- `security/description` for security fixes

### Commit Messages

Write clear and concise commit messages that explain what changes were made and why. Follow these guidelines:

- Use the present tense ("Add feature" not "Added feature")
- Use the imperative mood ("Move cursor to..." not "Moves cursor to...")
- Limit the first line to 72 characters or less
- Reference issues and pull requests where appropriate

### Pull Request Process

1. **Fork the repository** and create your branch from `main`
2. **Ensure code quality** by running `make lint`
3. **Ensure all tests pass** by running `make test unit`
4. **Update documentation** if necessary
5. **Submit a pull request** to the `main` branch
6. **Respond to feedback** from maintainers during the review process
7. **Update your PR** if requested with additional changes

## Reporting Issues

When reporting issues, please include as much information as possible:

1. **Steps to reproduce** the issue
2. **Expected behavior** and what actually happened
3. **Environment details**: daiv-sandbox version (`GET /-/version/`), Docker version, runtime (`runsc` or `runc`), OS, etc.
4. **Screenshots** if applicable
5. **Possible solutions** if you have suggestions

## License

By contributing to DAIV Sandbox, you agree that your contributions will be licensed under the project's [Apache-2.0 license](LICENSE).

---

Thank you for contributing to DAIV Sandbox! Your efforts help make this project better for everyone.
