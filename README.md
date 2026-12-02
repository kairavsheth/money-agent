# money-agent

A money agent for one household: an Android app that captures every transaction and a backend that
keeps a double-entry ledger, syncs Splitwise and email, and runs the agent.

- What and why: [docs/spec.md](docs/spec.md) (copied from the design doc)
- How to build it: [AGENTS.md](AGENTS.md) and [schema.sql](schema.sql)
- Where it stands: [docs/PROGRESS.md](docs/PROGRESS.md)
- Deploying: [docs/deploy.md](docs/deploy.md)

## Backend quick start

Go (version in `go.mod`), Postgres 16+, and Python with `beancount` for the books check.

```sh
go build ./...
# tests need a Postgres where the user can create databases and roles
TEST_DATABASE_URL='postgres://postgres:postgres@localhost:5432/postgres?sslmode=disable' \
BEANCHECK_PYTHON=python3 go test ./...
```

Local run: set `DATABASE_URL` (owner) and `APP_DATABASE_URL` (a login role in `money_app`), then
`go run ./cmd/moneyctl migrate` and `go run ./cmd/server`.
