---
name: fiber-v2-migration
description: Migrate selected Fiber v2 code by hand or upgrade a whole project with the official Fiber CLI.
---

# Migrating from Fiber v2 to v3

For a single handler or other scoped change, edit only the requested code. Do not run the whole-project migrator.

- Use the `github.com/gofiber/fiber/v3` import and change `*fiber.Ctx` to `fiber.Ctx`.
- Replace parser methods such as `c.BodyParser(&dst)` with `c.Bind().Body(&dst)`. Return any binding error.
- When relevant, replace `app.Mount(prefix, sub)` with `app.Use(prefix, sub)`, and `app.Static` with Fiber's [static middleware](https://docs.gofiber.io/middleware/static/).

For a whole-project upgrade, use the official CLI from the app directory:

```bash
go install github.com/gofiber/cli/fiber@latest
fiber migrate --to v3
```

The command rewrites project files and runs `go mod tidy`, `go mod download`, and `go mod vendor` by default. Add `--skip_go_mod` to skip those Go module commands. In either case, review the diff against [What's New in Fiber v3](https://docs.gofiber.io/whats_new/) and run the app's tests.
