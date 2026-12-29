# Contributing

Before making any changes to this repository, we kindly request you to initiate discussions for proposed changes that do not yet have an associated [issue](https://github.com/gofiber/fiber/issues). Please use our [Discord](https://gofiber.io/discord) server to initiate these discussions. For [issues](https://github.com/gofiber/fiber/issues) that already exist, you may proceed with discussions using our [issue](https://github.com/gofiber/fiber/issues) tracker or any other suitable method, in consultation with the repository owners. Your collaboration is greatly appreciated.

The [organization-wide contributing guidelines](https://github.com/gofiber/.github/blob/main/CONTRIBUTING.md) apply here as well; this file adds the rules specific to `Fiber`.

Please note: we have a [code of conduct](https://github.com/gofiber/.github/blob/main/CODE_OF_CONDUCT.md), please follow it in all your interactions with the `Fiber` project.

## Pull Requests or Commits

Pull request titles and commit messages start with one of these prefixes:

> 🐛 bug:, 🔥 feat:, 📒 docs:, 🧹 chore:

- 🐛 bug: Improve flow
- 🔥 feat: Add flow to add person
- 📒 docs: Translate to Portuguese middleware redirect
- 🧹 chore: Rename file X to Y

All pull requests that contain a feature or fix are mandatory to have unit tests. Your PR is only to be merged if you respect this flow.

Please do not copy the request/response plumbing from one test into the next, and do not write another fake storage or clock: the helpers in [`internal/apptest`](https://github.com/gofiber/fiber/tree/main/internal/apptest), [`internal/storagetest`](https://github.com/gofiber/fiber/tree/main/internal/storagetest) and [`internal/clocktest`](https://github.com/gofiber/fiber/tree/main/internal/clocktest) cover them, and tests that differ only in their data belong in one table-driven test with a subtest per row. Every test and subtest starts with `t.Parallel()`, except a test that calls `testing.AllocsPerRun` and one that installs package-level state other tests read: those stay sequential and say why in a comment. The helpers, these exceptions in detail and the compact layout the test files use (single-statement closures and short table rows on one line, no blank line after `t.Parallel()`) are described in [`AGENTS.md`](https://github.com/gofiber/fiber/blob/main/AGENTS.md), and `go test ./internal/testconventions` checks them: a justified exception takes a `// conventions:ignore <rule>: <reason>` comment above the test, and a marker that silences nothing fails the check.

Before you push, run `make format`, `make lint` and `make test`; `make help` lists the other targets, such as `make markdown` for documentation changes and `make generate` to regenerate the msgp and interface code.

## 👍 Contribute

If you want to say **thank you** and/or support the active development of `Fiber`:

1. Add a [GitHub Star](https://github.com/gofiber/fiber/stargazers) to the project.
2. Tweet about the project [on your 𝕏 (Twitter)](https://x.com/intent/tweet?text=%F0%9F%9A%80%20Fiber%20%E2%80%94%20is%20an%20Express.js%20inspired%20web%20framework%20build%20on%20Fasthttp%20for%20%23Go%20https%3A%2F%2Fgithub.com%2Fgofiber%2Ffiber).
3. Write a review or tutorial on [Medium](https://medium.com/), [Dev.to](https://dev.to/) or personal blog.
4. Support the project by becoming a [GitHub Sponsor](https://github.com/sponsors/gofiber).

## Generated API documentation

Some documentation pages take signatures, doc comments and examples from the Go source, for example
[`docs/addon/retry.md`](../docs/addon/retry.md). Everything between a `<!-- go:doc ... -->` and a `<!-- /go:doc -->`
line is generated: change the Go code instead, run `make generate` and commit the updated page. The text around the
blocks is handwritten, so do not repeat generated facts such as default values there.

A page with `<!-- go:doc-all -->` has to list every exported name of its package, so new API there needs a
documentation update. The [`api-docs` section](https://github.com/gofiber/.github#api-docs) of `gofiber/.github`
describes all markers and how to add them to another page.
