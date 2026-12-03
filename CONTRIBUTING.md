# Contributing

Issues and pull requests are welcome. For anything beyond a small fix, open an
issue first so the change can be discussed before you write it.

## Build and check

You need Go (the version is in [`.go-version`](.go-version)).

```sh
make build   # gofmt check, then go install
make test    # unit tests
make vet
make lint    # the same golangci-lint version as CI
```

`make fmt` formats the code.

Acceptance tests run against a real PostgreSQL server: `make testacc` uses
Docker, `make testacc_container` uses Apple's `container` CLI or Docker. The
setup, the superuser and non-superuser (RDS-like) profiles and how to run a
subset are described in [Developing the Provider](README.md#developing-the-provider)
and in the scripts in [`tests/`](tests/).

Acceptance tests run in parallel: start a new one with `t.Parallel()`, use
`ProviderFactories: testAccProviderFactories` and give every role, database
and other server-wide object a unique name (`testUniqueName`,
`setupTestDatabase`). Leave `t.Parallel()` out when the test changes or counts
something other tests share: environment variables (`t.Setenv`), sessions and
connection pools, process-wide caches, replication slots and workers,
extensions or foreign servers in the `postgres` database. Go runs those tests
first, one at a time, and the parallel ones after them. `go test -parallel 1`
runs everything one test at a time.

## Pull requests

- Sign off every commit (see [below](#sign-off-your-commits)).
- Link the issue the PR fixes or implements.
- Add an entry under `## [Unreleased]` in [`CHANGELOG.md`](CHANGELOG.md), with
  the issue or PR number.
- If you change a resource or data source, update its page in
  [`website/docs/`](website/docs/) in the same PR.

CI runs `make test`, `make vet`, golangci-lint and the acceptance suite on
PostgreSQL 12, 16, 18 and 19, each with the superuser and the non-superuser
profile. PRs that only touch documentation skip the acceptance tests. To test
every supported PostgreSQL version (12 to 19), ask a maintainer to add the
`full-matrix` label to the PR.

## Sign off your commits

This project uses the [Developer Certificate of Origin](DCO) (DCO) instead of
a contributor license agreement. A `Signed-off-by` line in a commit message
certifies that you wrote the change, or otherwise have the right to submit it,
under the project's license ([MPL-2.0](LICENSE)). The certificate is short;
read it before your first sign-off.

Every commit of a pull request needs a sign-off with the email of its author:

```text
Signed-off-by: Jane Doe <jane@example.com>
```

`git commit --signoff` (`-s`) adds it with your `user.name` and `user.email`.
To sign off commits you have already made, then update the PR:

```sh
git commit --amend --signoff --no-edit   # the last commit
git rebase --signoff HEAD~3              # the last three commits
git push --force-with-lease
```

The `dco` check fails a pull request with a commit that isn't signed off.
`scripts/check-dco.sh` runs the same check locally, on `origin/main..HEAD` by
default (pass another range as the argument, e.g. `upstream/main..HEAD`).
Merge commits and pull requests opened by Dependabot are exempt.

When you bring in someone else's work, such as a change from
[cyrilgdn/terraform-provider-postgresql](https://github.com/cyrilgdn/terraform-provider-postgresql)
or another MPL-2.0 project, keep its author as the commit author or credit them
in the PR, and sign the commit off yourself: that is case (b) or (c) of the
certificate. The check accepts the committer's sign-off for such commits.

## Security issues

Don't open a public issue; see [SECURITY.md](SECURITY.md).
