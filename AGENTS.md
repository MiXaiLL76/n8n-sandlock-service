# AGENTS.md

## After every code change

Always run the following checks after modifying Go files:

```sh
make fmt-check
make vet
make lint
make test
```

`make vet` and `make lint` check the code for Linux, so they work on every
machine. `make test` runs the tests that start no sandbox. Some packages build
for Linux only, so run it on Linux.

`make lint` needs golangci-lint v2.15.0. Install it with
`go install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.15.0`.
It reports only issues in code that changed since `LINT_BASE`, which is
`origin/main` by default. Do not add `//nolint` to silence a finding unless the
code is correct as it is. Give the reason in the comment, for example
`//nolint:forbidigo // <reason>`.

After modifying anything under `sdk/`, run:

```sh
make sdk-test
```

After modifying shell scripts, run:

```sh
make shell-fmt
make shell-lint
```

These need `shfmt` v3.13.1 and `shellcheck` v0.11.0.

Fix any issues before committing.

## Sandlock

The service confines sandboxes with [sandlock](https://github.com/multikernel/sandlock).
The code that starts a sandbox needs cgo and `libsandlock_ffi.so`, so it builds
only with the `sandlock` tag (`internal/sandlock/start_enabled.go`). The image
builds with the tag. Without it the binary compiles and its tests run, but it
starts no sandbox.

After modifying `internal/sandlock/` or `internal/runner/runtime/sandlock/`,
also run the tests with the tag, on a Linux host with Landlock ABI 6 and the
library installed (see `Dockerfile`):

```sh
make test-sandlock
```

The version of `github.com/multikernel/sandlock/go` in `go.mod` and
`SANDLOCK_VERSION` in `Dockerfile` must be the same.

Do not call `Confine` of the sandlock library. Use `Sandbox.Popen` only.

Do not edit the module path in generated `*.pb.go` files with a text
replacement: the path is in a binary descriptor with a length. Regenerate them
with `protoc`.

## When making changes to the API

Always document them into docs/API.md.
Make sure for any changes we make the SDK is aligned.

## Keep documentation up-to-date

Remember to update any relevant documentation in the docs/ folder if any of the changes affect them.

Document what the code does today, never what is planned.
Keep documentation as short as possible.

## Security review before reporting done

After changing anything other than docs or tests, review the diff for security
regressions before you report the work done. Use a fresh context where the
tooling allows.

All sandboxes and the service have the same user and the same network. Check
each change against these rules:

- A sandbox gets no grant on a path that holds data of the service or of
  another sandbox.
- No service socket is in a path that a sandbox can write.
- The service does not listen on a port for its own internal traffic.

## Conventions

### Comments

- Keep all comments short. Write them in Simplified Technical English.
- Document WHY only when the reason is not obvious. Do not document WHAT the
  code does, unless the code is unusual or unclear.
- When you use a bit shift (`<<`), add a comment that gives the value (for
  example, `4 << 20 // 4 MiB`).
- Document the purpose of each `.go` file. Test files and generated files
  (marked `DO NOT EDIT`) are exceptions.
- Document the purpose of a struct field when its name does not make it clear.

### Naming

- Give each lookup map a `byX` suffix that tells its key (for example,
  `sandboxesByID`). Sets (`map[K]struct{}`) and fields that mirror an external
  or wire format (for example, `Env`, `Labels`) are exceptions.
- Use descriptive names. Do not use abbreviations. Method receivers are an
  exception: they can use short names (for example, `func (s *Server)`).
