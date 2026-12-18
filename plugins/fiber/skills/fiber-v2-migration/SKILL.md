---
name: fiber-v2-migration
description: Migrate a Go application from Fiber v2 to Fiber v3 using the official Fiber CLI.
---

# Migrating from Fiber v2 to v3

Install the official CLI, then run the migration from your app directory:

```bash
go install github.com/gofiber/cli/fiber@latest
fiber migrate --to v3
```

Review the diff, read [What's New in Fiber v3](https://docs.gofiber.io/whats_new/) for changes the CLI did not cover, and run your app's tests.
