# Contributing

Thank you for helping. For anything larger than a small correction, please open an issue first, so that we agree on the direction before you spend time on it.

## Set up

You need Go 1.27 and Node 24 or newer.

```sh
make build           # builds the dashboard and bin/agentgov
bin/agentgov demo    # runs it with invented data
make test            # all tests with the race detector, with SQLite
make lint            # needs golangci-lint 2
```

To test with PostgreSQL as well, which GitHub does for every change:

```sh
docker run -d --rm -p 55432:5432 -e POSTGRES_HOST_AUTH_METHOD=trust postgres:18-alpine
AGENTGOV_TEST_POSTGRES=postgres://postgres@127.0.0.1:55432/postgres make test
```

To work on the dashboard, start the demo, and then the development server, which passes API requests on to it:

```sh
cd web && npm run dev
```

[Architecture](docs/architecture.md) explains how the parts fit together and why.

## What we look for

- **Rules stay simple and safe.** Everything that decides whether an agent may do something uses fixed rules, fails closed, and has a test for the case in which it must refuse.
- **Tests go through the front door.** Start the gateway, send HTTP requests, and look at what the model server, the client, and the audit log received. Test properties that matter to somebody, not the shape of the code.
- **Few dependencies.** Each one is code that every user has to trust. Explain in the pull request why the standard library is not enough.
- **Comments say why.** What the code does should be clear from the code.
- **Only open models.** Support for a closed model is welcome only where it comes for free with a common format.
- **Plain language.** Texts in the dashboard, errors, and guides use short, complete sentences and British spelling. An error says what happened and what to do next.

## Changes to the database

Migrations are the numbered files in [internal/store/migrations](internal/store/migrations). They run at the start, each in one transaction, on SQLite and on PostgreSQL.

- Never change a file that has been part of a release. Add a new one.
- While somebody updates several copies, the previous version still works with the new tables. So add columns with a default, and remove or rename something only one release after the code has stopped using it.

## The list of models

The copy in `internal/catalog/seed.json` comes from [models.dev](https://github.com/anomalyco/models.dev), and a workflow refreshes it every week. Please send corrections about models there, so that everybody gets them. Benchmarks, licence classes, and the estimate of a model's quality are in `internal/catalog`.

## Pull requests

- Keep one pull request to one purpose, and describe the problem before the solution.
- Add a line to [CHANGELOG.md](CHANGELOG.md) if users will notice the change.
- The checks on GitHub have to pass on Linux, Windows, and macOS.

By contributing, you agree that your work is published under the [Apache License 2.0](LICENSE).

## Test versions

Every change gets programs for all systems. Open its run under [CI](https://github.com/JosephkPaul/agent-governance/actions/workflows/ci.yml) and download *programs*. You have to be signed in to GitHub, and it keeps them for a week.

## Releases

Give the changes under "Unreleased" in [CHANGELOG.md](CHANGELOG.md) a version and a date. Then open [Release](https://github.com/JosephkPaul/agent-governance/actions/workflows/release.yml) on GitHub and press "Run workflow". It runs all checks, builds the programs and the container image, and publishes them with the notes from the change log. The tag comes last, so when something fails, repair it and press the button again.

## Security problems

Please do not open a public issue. [SECURITY.md](SECURITY.md) says how to report them.
