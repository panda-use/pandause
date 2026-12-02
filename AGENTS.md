# AGENTS.md

## Rules

1. Write no documentation.
2. Write no unit tests and no integration tests. The only tests allowed are a few lean component tests: each runs the whole component on a happy path, straight from the code (for a Go module, `go test` and you are done), with no image build.
3. Write no comments.
4. Keep the code clean and easy to follow.
5. Build only the happy path. Skip edge cases unless they are truly needed.
6. When something goes wrong, log an error or a warning and move on.
7. Use the latest stable version of the language and of every library and tool, and pick the most popular, well-maintained library for each job.
8. Write the least code possible. Each change adds the fewest lines it can and deletes dead, duplicated or over-general code it touches. Aim for zero or negative net lines week over week while features grow. Fewer lines must also mean simpler code: no clever one-liners, dense nesting or code golf.
9. Never force push to GitHub. Prepare changes so they can be pushed without force pushing.
