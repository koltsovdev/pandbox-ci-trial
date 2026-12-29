# Contributing

GitHub issues and pull requests are open. Use an issue for a bug report or a
proposal. For a pull request, describe the behavior it changes, link the issue if
there is one, and list the checks you ran and their results. Add a regression
test when the change fixes a bug that existing tests miss. Credit any borrowed
material and identify its source and license.

Maintainers review GitHub issues and pull requests manually. An accepted pull
request is transferred to GitLab for the project's checks. The maintainers keep
the original signed commits in the private workspace. The public commit credits
contributors with `Co-authored-by` trailers using their approved public email
or no-reply address. The maintainer links the public commit or range from the
pull request after publication.

Report suspected vulnerabilities privately through [SECURITY.md](../SECURITY.md).
Remove credentials and private workspace data from examples and logs.

## Local checks

Use Go 1.26.12 or newer, Node.js 22.22.2+ (22.x), 24.15+ (24.x) or 26+,
and npm. Run these commands from the repository root:

```sh
make test
make vet
make api-lint
make build
```

The web targets install packages from the lockfile and build the
[patched xterm.js sources](../runtime-agent/patches/README.md).
Run `make agent-test` for changes to the runtime agent.

## License and sign-off

Contributions to Pandbox are submitted under the [MIT License](../LICENSE).
By signing off, you certify your contribution under the
[Developer Certificate of Origin 1.1](https://developercertificate.org/).

Set the name and email you want Git to record. A GitHub-provided no-reply
address is fine when it is used consistently. Sign off each commit:

```sh
git commit -s
```

Pandbox requires each accepted commit to have a `Signed-off-by: Name <email>`
trailer with the same name and email as the commit's Author. Maintainers ask
contributors to correct missing or mismatched sign-offs before accepting the
pull request.
